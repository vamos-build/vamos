package worker

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vamos-build/vamos/internal/cache"
	"github.com/vamos-build/vamos/internal/graph"
	"github.com/vamos-build/vamos/internal/remote"

	"golang.org/x/sys/unix"
)

// workerToolCachesDir is the directory of the build cache, vamos/ beside the graph root, that holds the tool caches
// of workers started with --tool-caches: one directory per graph root, named for its digest, holding one per cache
// epoch, below which the layout is a standalone build's.
const workerToolCachesDir = "worker-tool-caches"

// cleanupInterval is how often the cleanup loop tries again while anything is left to do.
const cleanupInterval = 5 * time.Second

// noWait is a wait that has ended, for a reap that waits for nothing.
var noWait = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// killSettle is how long a pass of the cleanup loop waits, in all, for the cgroups it killed to empty, before it tries
// again later.
const killSettle = time.Second

// toolCaches is how a worker started with --tool-caches keeps the workspaces' tool caches: under
// <cacheDir>/worker-tool-caches/<digest of the graph root>/<cache epoch>/, the epoch the coordinator names with each
// assignment and registration, so that a prune, which makes a new epoch, gives every cache empty.
//
// The assignment loop chooses each attempt's directory, in memory, in the order the coordinator made the assignments;
// the cleanup loop, a goroutine of its own, does all the filesystem work: it sets aside, by renaming it to trash beside
// the root, every epoch but the current one that no attempt has pinned, and deletes the trash.
// An epoch the cleanup loop has reserved, while it moves or deletes it, is given to no attempt, whose caches are then
// empty. Nothing is set aside while cgroups an earlier run of the worker left still hold processes, which may have
// caches mounted, nor while the worker's cgroups can't be listed.
type toolCaches struct {
	root    string                           // <cacheDir>/worker-tool-caches/<digest of the graph root>
	logf    func(format string, args ...any) // the worker's log
	cgroups cgroupOps
	// interval is how often the cleanup loop tries again while anything is left to do; tests shorten it.
	interval time.Duration
	// killSettle is how long a pass waits for the cgroups it killed to empty; tests shorten it.
	killSettle time.Duration
	// rename and removeAll set an epoch aside and delete it, a delete stopping between subtrees once ctx ends, so that
	// the worker's shutdown never waits for a large one, whose rest the next start deletes; tests replace them.
	rename    func(from, to string) error
	removeAll func(ctx context.Context, path string) error
	// listed, if set, runs once the cleanup loop has listed the root, before it reserves anything; tests set it.
	listed func()

	wake chan struct{} // wakes the cleanup loop; buffered, so that a wake while it works isn't lost

	mu       sync.Mutex
	current  string            // the epoch the coordinator named last, "" before any
	reserved map[string]bool   // epochs the cleanup loop is moving or deleting
	pins     map[string]int    // epochs that running attempts' caches are in, by how many
	retry    map[string]string // reserved epochs whose delete failed, by name, at the path to delete again
	trash    []string          // trash whose delete failed, to delete again
	// oldTrash says that the trash an earlier run left is still to be found, as a listing that failed leaves it.
	oldTrash bool
	// tracked holds the attempts' cgroups this run of the worker made, by attempt ID, recorded before each is made and
	// kept until it is gone, each with the epoch its attempt pinned, "" for none, so that a listing of the cgroups
	// never counts one of them as an earlier run's.
	tracked map[string]string
	handed  map[string]bool // tracked cgroups whose attempts have ended, that the cleanup loop removes
	// leftovers holds the IDs of cgroups an earlier run left that still exist, which block setting aside; scan says
	// the worker's cgroups must be listed again to find them, as at the start and after a listing failed.
	leftovers map[string]bool
	scan      bool
}

// cgroupOps is what the cleanup loop does to attempts' cgroups; tests replace it to make kills stick or fail.
type cgroupOps struct {
	list     func() ([]string, error) // the IDs of the attempts' cgroups there are
	kill     func(id string) error    // kills every process in an attempt's cgroup and those beneath it
	populate func(id string) (bool, error)
	remove   func(id string) error // removes an attempt's cgroup and those beneath it, from the bottom, if empty
}

// containmentOps returns the cgroup operations of c.
func containmentOps(c *containment) cgroupOps {
	return cgroupOps{list: c.leftovers, kill: c.killTree, populate: c.populated, remove: c.removeTree}
}

// newToolCaches returns how a worker whose container store's graph root is graphRoot keeps tool caches, or an error if
// the graph root can't be resolved, when the worker keeps none. The graph root is made absolute, cleaned and its
// symbolic links resolved, made first with mode 0700, as the store would make it, if it is missing, so that a restart
// that spells it differently, or reaches it through a link under another parent, finds the same caches.
func newToolCaches(graphRoot string, c *containment, logf func(string, ...any)) (*toolCaches, error) {
	abs, err := filepath.Abs(graphRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("making the graph root %s: %w", abs, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("resolving the graph root %s: %w", abs, err)
	}
	sum := sha256.Sum256([]byte(resolved))
	root := filepath.Join(filepath.Dir(resolved), "vamos", workerToolCachesDir, hex.EncodeToString(sum[:]))
	tc := &toolCaches{
		root:       root,
		logf:       logf,
		cgroups:    containmentOps(c),
		interval:   cleanupInterval,
		killSettle: killSettle,
		rename:     os.Rename,
		wake:       make(chan struct{}, 1),
		reserved:   map[string]bool{},
		pins:       map[string]int{},
		retry:      map[string]string{},
		tracked:    map[string]string{},
		handed:     map[string]bool{},
		leftovers:  map[string]bool{},
		scan:       true,
		oldTrash:   true,
		removeAll:  removeUntil,
	}
	return tc, nil
}

// removeUntil removes path and what it holds, never following a symbolic link, which it removes as it is, nor crossing
// a mount, a bind mount of the same filesystem included, whose mount point it leaves, saying so, so that nothing
// outside path's own tree is reached. Each directory is opened relative to the one holding it, so that no path is too
// long; like os.RemoveAll, it holds a directory open for each level it is below. It goes on past an entry it can't
// remove, and reports how many it couldn't, naming the first, and stops, with ctx's error, at the next entry once ctx
// has ended, leaving the rest for a later call.
func removeUntil(ctx context.Context, path string) error {
	path = filepath.Clean(path)
	parent, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return err
	}
	defer unix.Close(parent)
	r := &remover{ctx: ctx}
	err = r.removeAt(parent, path)
	if s := (*stuckEntries)(nil); errors.As(err, &s) {
		return fmt.Errorf("%d entries of %s can't be removed, the first: %w", s.count, path, s.first)
	}
	return err
}

// stuckEntries is how many entries of a tree a delete couldn't remove, and the first's failure, which a directory
// passes up whole, so that a report is made once, and stays short however deep the tree.
type stuckEntries struct {
	count int
	first error
}

func (s *stuckEntries) Error() string {
	return fmt.Sprintf("%d entries can't be removed, the first: %v", s.count, s.first)
}

func (s *stuckEntries) Unwrap() error { return s.first }

// removeBatch is how many names removeAt reads of a directory at a time.
const removeBatch = 1024

// The calls the remover makes that tests replace: unlinkat to make an entry stick, openat2 and statx to make them
// missing.
var (
	unlinkat = unix.Unlinkat
	openat2  = unix.Openat2
	statx    = unix.Statx
)

// remover is one removeUntil's delete.
type remover struct {
	ctx context.Context
}

// openDir opens the directory path, the entry name of dir, never through a symbolic link nor across a mount.
func (r *remover) openDir(dir int, name, path string) (int, error) {
	how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH}
	fd, err := openat2(dir, name, &how)
	switch {
	case errors.Is(err, unix.EXDEV):
		return -1, fmt.Errorf("%s is a mount point, which is left alone: %w", path, err)
	case !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EINVAL):
		return fd, err
	}
	// Without openat2, the directory is opened without following a link, and refused once open if its mount isn't
	// its parent's, by mount ID, as statx gives it on every kernel since 5.8, which no spelling of a path nor a later
	// mount can fool. Where neither can tell, as under a seccomp profile that refuses both, it is left alone: a worker
	// needs cgroup.kill, from 5.14, so only a filter refuses them, and nothing else tells a bind mount apart.
	fd, err = unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var parent, child unix.Statx_t
	perr := statx(dir, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &parent)
	cerr := statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &child)
	switch {
	case perr != nil || cerr != nil || parent.Mask&child.Mask&unix.STATX_MNT_ID == 0:
		// Said, not wrapped, so that an ENOENT of statx's is never taken for an entry that has gone.
		err = fmt.Errorf("%s is left alone, as neither openat2 nor statx's mount IDs can tell whether it is a mount "+
			"point: %v", path, cmp.Or(perr, cerr, error(unix.ENOTSUP)))
	case parent.Mnt_id != child.Mnt_id:
		err = fmt.Errorf("%s is a mount point, which is left alone: %w", path, unix.EXDEV)
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// removeAt removes path, the entry name of the directory dir, as removeUntil says.
func (r *remover) removeAt(dir int, path string) error {
	ctx, name := r.ctx, filepath.Base(path)
	if err := ctx.Err(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		if err := unlinkat(dir, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("removing %s: %w", path, err)
		}
		return nil
	}
	fd, err := r.openDir(dir, name, path)
	if errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	// The names are read a batch at a time, as os.RemoveAll reads them, in sweeps through the whole directory, each
	// going on past an entry that can't be removed, so that one stuck entry keeps none after it from going, and the
	// directory is swept again from the start for as long as a sweep removes something, since removing entries as it
	// is read can skip some on filesystems that move its offsets. The last sweep's failures are counted, the first
	// named, so that a report stays short however deep the tree.
	for {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		var first error
		failures, removed := 0, 0
		for {
			names, readErr := f.Readdirnames(removeBatch)
			for _, child := range names { // the names a failed read returned are removed too
				err := r.removeAt(fd, filepath.Join(path, child))
				switch {
				case err != nil && ctx.Err() != nil:
					return ctx.Err()
				case err != nil:
					count, cause := 1, err
					if s := (*stuckEntries)(nil); errors.As(err, &s) {
						count, cause = s.count, s.first
					}
					if failures += count; first == nil {
						first = cause
					}
				default:
					removed++
				}
			}
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return fmt.Errorf("reading %s: %w", path, readErr)
			}
			if len(names) == 0 || readErr != nil {
				break
			}
		}
		if failures > 0 && removed == 0 {
			return &stuckEntries{count: failures, first: first}
		}
		if removed == 0 {
			break // nothing was left
		}
	}
	if err := unix.Unlinkat(dir, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("removing %s: %w", path, err)
	}
	return nil
}

// signal wakes the cleanup loop.
func (tc *toolCaches) signal() {
	select {
	case tc.wake <- struct{}{}:
	default:
	}
}

// observe makes epoch, if it is a valid one, the worker's current epoch, as the coordinator named it last, and wakes
// the cleanup loop if it changed; tc.mu must be held.
func (tc *toolCaches) observe(epoch string) {
	if !cache.ValidCacheEpoch(epoch) || epoch == tc.current {
		return
	}
	tc.current = epoch
	tc.signal()
}

// registered takes the epoch a registration carries, before the worker's first poll, so that a worker the pool sends
// no work still sets its old caches aside.
func (tc *toolCaches) registered(reg remote.Registration) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	tc.observe(reg.CacheEpoch)
}

// choose returns where the attempt a keeps the workspace's tool caches, its run.AttemptInput.ToolCacheRoot, and
// whether it pinned that epoch, which release unpins: "" for empty caches, as for a request that mounts none, asks
// for them empty, names no environments, as one whose environments were dropped for size, or comes without a valid
// epoch, or with one the cleanup loop has reserved. Any valid epoch an assignment carries becomes the current one,
// a push's included, whatever is chosen. It does no filesystem work, so that it never holds an assignment past its
// lease, and is called in the assignment loop, in the order the coordinator made the assignments, so that no later
// epoch is chosen before an earlier one.
func (tc *toolCaches) choose(a *remote.Assignment) (root string, pinned bool) {
	if tc == nil {
		return "", false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	tc.observe(a.CacheEpoch)
	req := a.Request
	switch {
	case req == nil || req.Action == nil || len(req.Action.ToolCaches) == 0 || req.NoToolCaches:
		return "", false
	case len(req.CacheEnvironments) == 0 || !cache.ValidCacheEpoch(a.CacheEpoch) || tc.reserved[a.CacheEpoch]:
		return "", false
	case graph.CheckWorkspaceName(req.Workspace) != nil: // which the subprocess would give empty caches
		return "", false
	}
	tc.pins[a.CacheEpoch]++
	return filepath.Join(tc.root, a.CacheEpoch), true
}

// track records the cgroup of the attempt id, which pinned epoch, "" for none, before it is made, and before the
// attempt's goroutine starts, so that the pin is held from the moment it was chosen.
func (tc *toolCaches) track(id, epoch string) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	tc.tracked[id] = epoch
}

// ended hands the cgroup of the attempt id, whose goroutine has ended, so that nothing will create, enter or use the
// cgroup again, to the cleanup loop, which kills what is left in it and removes it, releasing the epoch it pinned
// once it is gone. One that is gone already, or was never made, releases its pin at once.
func (tc *toolCaches) ended(id string) {
	if tc == nil {
		return
	}
	if gone, _ := tc.settle(id, noWait); !gone { // not waited for: the cleanup loop waits
		tc.mu.Lock()
		tc.handed[id] = true
		tc.mu.Unlock()
	}
	tc.signal()
}

// settle kills what is left in the tracked cgroup of the attempt id and removes it, and once it is gone, untracks it
// and releases the epoch its attempt pinned; it reports whether it is gone, and what failed.
func (tc *toolCaches) settle(id string, wait context.Context) (gone bool, err error) {
	if gone, _, err := tc.reap(id, wait); !gone {
		return false, err
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if epoch := tc.tracked[id]; epoch != "" {
		if tc.pins[epoch]--; tc.pins[epoch] <= 0 {
			delete(tc.pins, epoch)
			tc.signal() // the cleanup loop may set it aside now
		}
	}
	delete(tc.tracked, id)
	delete(tc.handed, id)
	return true, nil
}

// reap kills what is left in the cgroup of the attempt id, and in those beneath it, and removes them, from the bottom
// up, once they are empty; it reports whether they are gone, whether they are known to hold no process, as when only
// their removal failed, and what failed.
func (tc *toolCaches) reap(id string, wait context.Context) (gone, empty bool, err error) {
	populated, err := tc.cgroups.populate(id)
	if err == nil && populated {
		if err = tc.cgroups.kill(id); err == nil {
			// The kill's processes exit as they are reached, so their cgroup empties a little after it: it is waited
			// for until wait ends.
			for {
				if populated, err = tc.cgroups.populate(id); err != nil || !populated || wait.Err() != nil {
					break
				}
				select {
				case <-wait.Done():
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
	}
	if err != nil || populated {
		return false, false, err
	}
	if err := tc.cgroups.remove(id); err != nil {
		return false, true, err
	}
	return true, true, nil
}

// cleanup runs the cleanup loop until ctx ends: it first deletes the root's trash that a kill during an earlier delete
// left, never a sibling worker's, then sets aside what it can each time it is woken, and again every interval while
// anything is left to do. It starts no rename once ctx has ended; trash it leaves undeleted the next start removes.
func (tc *toolCaches) cleanup(ctx context.Context) {
	timer := time.NewTimer(tc.interval)
	defer timer.Stop()
	for {
		more := tc.pass(ctx)
		if !more {
			timer.Stop()
		} else {
			timer.Reset(tc.interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-tc.wake:
		case <-timer.C:
		}
	}
}

// deleteOldTrash deletes the trash of this worker's root that an earlier run left, found by listing the root's parent
// and matching names, rather than by a glob, which a parent's name could hold pattern characters for; a listing that
// fails is tried again on the timer. It reports whether that is left to do.
func (tc *toolCaches) deleteOldTrash(ctx context.Context) (more bool) {
	tc.mu.Lock()
	find := tc.oldTrash
	tc.mu.Unlock()
	if !find {
		return false
	}
	parent, prefix := filepath.Dir(tc.root), filepath.Base(tc.root)+".trash-"
	entries, err := os.ReadDir(parent)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		tc.logFailure(ctx, "listing the tool caches set aside earlier in "+parent, err)
		return true
	}
	var found []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			found = append(found, filepath.Join(parent, e.Name()))
		}
	}
	tc.mu.Lock()
	tc.oldTrash = false
	queued := make(map[string]bool, len(tc.trash))
	for _, path := range tc.trash {
		queued[path] = true
	}
	for _, path := range found {
		if !queued[path] {
			tc.trash = append(tc.trash, path) // deleted with any other trash, as the pass goes on
		}
	}
	tc.mu.Unlock()
	return false
}

// pass does what the cleanup loop can now, and reports whether anything is left to do on the timer.
func (tc *toolCaches) pass(ctx context.Context) (more bool) {
	// The cgroups killed in a pass get one wait to empty between them, which ends as ctx does, so that stuck ones,
	// visited in turn, hold the loop, and the worker's shutdown, for no longer.
	// The cgroups are seen to before any delete, which could use the wait up.
	wait, stop := context.WithTimeout(ctx, tc.killSettle)
	defer stop()
	more = tc.settleHanded(ctx, wait)
	blocked, left := tc.checkLeftovers(ctx, wait)
	more = left || more
	if ctx.Err() != nil {
		return more
	}
	more = tc.deleteOldTrash(ctx) || more
	more = tc.retryDeletes(ctx) || more
	tc.mu.Lock()
	current := tc.current
	tc.mu.Unlock()
	if blocked || current == "" || ctx.Err() != nil {
		return more
	}
	entries, err := os.ReadDir(tc.root)
	if errors.Is(err, fs.ErrNotExist) {
		return more
	} else if err != nil {
		tc.logf("listing the tool caches in %s: %v; trying again later", tc.root, err)
		return true
	}
	if tc.listed != nil {
		tc.listed()
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return more
		}
		more = tc.setAside(ctx, e.Name()) || more
	}
	return more
}

// setAside reserves the entry name of the root, unless it is the current epoch or pinned, moves it to trash beside
// the root and deletes it, or deletes it in place if it can't be moved, and releases it once it is gone; it reports
// whether something is left to try again.
func (tc *toolCaches) setAside(ctx context.Context, name string) (more bool) {
	tc.mu.Lock()
	if name == tc.current || tc.pins[name] > 0 || tc.reserved[name] {
		tc.mu.Unlock()
		return false // a pin's release, or the epoch moving on, wakes the loop
	}
	tc.reserved[name] = true
	tc.mu.Unlock()
	path := filepath.Join(tc.root, name)
	trash := tc.root + ".trash-" + rand.Text()
	if err := tc.rename(path, trash); err != nil {
		// As on a full disk, which may refuse a rename: deleted in place, still reserved, so that no attempt uses it.
		tc.logf("setting the tool caches of epoch %s aside: %v; deleting them in place", name, err)
		if err := tc.removeAll(ctx, path); err != nil {
			tc.logFailure(ctx, "deleting the tool caches of epoch "+name, err)
			tc.mu.Lock()
			tc.retry[name] = path
			tc.mu.Unlock()
			return true
		}
		tc.release(name)
		return false
	}
	tc.release(name)
	// Deleted outside the store's locks, and outside the reservation: no attempt reaches the trash.
	if err := tc.removeAll(ctx, trash); err != nil {
		tc.logFailure(ctx, fmt.Sprintf("deleting the tool caches of epoch %s, set aside at %s", name, trash), err)
		tc.mu.Lock()
		tc.trash = append(tc.trash, trash)
		tc.mu.Unlock()
		return true
	}
	return false
}

// release ends the reservation of the epoch name, whose next attempt makes a fresh tree.
func (tc *toolCaches) release(name string) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	delete(tc.reserved, name)
}

// retryDeletes deletes again what earlier deletes left, a reserved epoch's whether or not it is still not current,
// releasing it once gone, and trash; it reports whether something is still left, which it keeps, though ctx ended.
func (tc *toolCaches) retryDeletes(ctx context.Context) (more bool) {
	tc.mu.Lock()
	retry := maps.Clone(tc.retry)
	trash := tc.trash
	tc.trash = nil
	tc.mu.Unlock()
	for name, path := range retry {
		if err := tc.removeAll(ctx, path); err != nil {
			tc.logFailure(ctx, "deleting the tool caches of epoch "+name, err)
			more = true
			continue
		}
		tc.mu.Lock()
		delete(tc.retry, name)
		delete(tc.reserved, name)
		tc.mu.Unlock()
	}
	var left []string
	for _, path := range trash {
		if err := tc.removeAll(ctx, path); err != nil {
			tc.logFailure(ctx, "deleting tool caches set aside at "+path, err)
			left = append(left, path)
		}
	}
	if len(left) > 0 {
		tc.mu.Lock()
		tc.trash = append(tc.trash, left...)
		tc.mu.Unlock()
		more = true
	}
	return more
}

// logFailure logs that what failed with err, unless ctx has ended, as the worker stops, when the next start deletes
// what is left.
func (tc *toolCaches) logFailure(ctx context.Context, what string, err error) {
	if ctx.Err() == nil {
		tc.logf("%s: %v; trying again later", what, err)
	}
}

// settleHanded kills what is left in the cgroups of ended attempts and removes them, releasing their pins once gone;
// it reports whether any is left.
func (tc *toolCaches) settleHanded(ctx, wait context.Context) (more bool) {
	tc.mu.Lock()
	var ids []string
	for id := range tc.handed {
		ids = append(ids, id)
	}
	tc.mu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return true // the worker stops: nothing more is started
		}
		if gone, err := tc.settle(id, wait); !gone {
			if err != nil {
				tc.logf("attempt %s: cleaning up its cgroup: %v; trying again later", id, err)
			} else {
				tc.logf("attempt %s: its cgroup still holds processes; killing them again later", id)
			}
			more = true
		}
	}
	return more
}

// checkLeftovers finds the cgroups an earlier run of the worker left, if it must list them, kills what they hold
// again and removes those that are empty, from the bottom up, and reports whether any still blocks setting aside, as
// one does whose processes may have caches mounted, or a listing that failed, which may hide some, and whether any is
// left to try again.
func (tc *toolCaches) checkLeftovers(ctx, wait context.Context) (blocked, left bool) {
	tc.mu.Lock()
	scan := tc.scan
	tc.mu.Unlock()
	if scan {
		ids, err := tc.cgroups.list()
		if err != nil {
			tc.logf("listing attempts' cgroups: %v; setting no tool caches aside until it can", err)
			return true, true
		}
		tc.mu.Lock()
		for _, id := range ids {
			if _, ours := tc.tracked[id]; !ours {
				tc.leftovers[id] = true
			}
		}
		tc.scan = false
		tc.mu.Unlock()
	}
	tc.mu.Lock()
	var ids []string
	for id := range tc.leftovers {
		ids = append(ids, id)
	}
	tc.mu.Unlock()
	var stuck []string
	for _, id := range ids {
		if ctx.Err() != nil {
			return true, true // the worker stops: nothing more is started
		}
		if gone, empty, err := tc.reap(id, wait); !gone {
			if err != nil {
				tc.logf("cleaning up the cgroup of attempt %s of an earlier run: %v", id, err)
			}
			if !empty {
				stuck = append(stuck, id) // its processes may have caches mounted
			}
			left = true // an empty one, whose removal failed, is removed later, and blocks nothing
			continue
		}
		tc.mu.Lock()
		delete(tc.leftovers, id)
		tc.mu.Unlock()
	}
	if len(stuck) > 0 {
		tc.logf("the cgroups of attempts %s of an earlier run still hold processes; setting no tool caches aside "+
			"until they are empty", strings.Join(stuck, ", "))
		return true, true
	}
	return false, left
}
