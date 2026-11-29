package run

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vamos-build/vamos/internal/cache"
	"github.com/vamos-build/vamos/internal/graph"
	"github.com/vamos-build/vamos/internal/sched"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.podman.io/buildah/define"
	"go.podman.io/storage"
	"golang.org/x/sys/unix"
)

// toolCachesDir is the directory of the build cache that holds the workspaces' tool caches:
// <workspace>/<label>/<owner>-<group>-<mapping>-<environment>/data,
// each of the first two named by the digest of a name,
// and the third by the rule's numeric IDs, the digest of the builder's ID mappings, or "host" without any,
// and the environment's image ID, or the digest of a target on scratch's "scratch/<platform>".
// Earlier versions left <owner>-<group>-<mapping> there, which no attempt mounts again, and prune removes.
const toolCachesDir = "tool-caches"

// toolCacheMount is a tool cache as an attempt mounts it for each of its run() steps.
type toolCacheMount struct {
	graph.ToolCache
	dir   string // on the host: the directory mounted
	empty bool   // dir is the attempt's own, made empty for it, rather than the workspace's cache
	// environment is what the workspace's cache is kept apart for, as Request.CacheEnvironments gives it; "" if empty.
	environment string
	// hostUID and hostGID are the cache's owner and group as the host sees them, through the builder's ID mappings.
	hostUID, hostGID uint32
	// location is where Path resolved in the container before its steps, which every check holds it to,
	// and existed says that an empty directory was there then, which dev and ino identify.
	location string
	existed  bool
	dev, ino uint64
}

// toolCaches is what a target's tool caches are, once its builder exists.
type toolCaches struct {
	mounts   []*toolCacheMount // sorted by path, as the action gives them
	temp     string            // the directory of the attempt's own empty caches, if any, which it deletes
	prepared bool              // the mount points were made, just before the first run() step
	// secrets are those of every run() step, whose files no resolution may pass through a cache on the way to,
	// at any check; each step's alone must not overlap a cache, as that step runs.
	secrets []graph.Secret
}

// systemRoots are the directories that buildah's chroot isolation mounts itself in every run() step, from the host's
// side, following a symbolic link there as the host sees it.
var systemRoots = []string{"/dev", "/proc", "/sys"}

// boundFiles are the files that buildah's chroot isolation binds into every run() step, the last three on a FIPS host
// alone, each resolved in the image before each run() step, the two crypto-policies leaves apart.
var boundFiles = []string{
	"/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/run/.containerenv", "/run/secrets",
	"/etc/crypto-policies/back-ends", "/etc/crypto-policies/config",
}

// resolution is where a path leads in a container's root filesystem, followed as the container would follow it,
// never leaving it.
type resolution struct {
	location string // clean and absolute, as the container sees it
	// through is every directory it passed through on the way, in order, its end and the root, which no cache can be,
	// left out.
	through []string
	// unfollowable says why the kernel couldn't follow the path to its location, where a step would fail to reach it:
	// a ".." after a missing component or a file, or a component beneath a file; "" if it could. Setup makes only
	// missing components that end the path, which it can.
	unfollowable string
}

// maxSymlinks is how many symbolic links Linux follows in resolving one path before it fails with ELOOP.
const maxSymlinks = 40

// resolveIn resolves p, an absolute path, in the root filesystem at root, following symbolic links within it as
// securejoin does, a ".." at its top staying there and a missing component taken as it is, and returns where it
// leads and what it passed through, and whether the kernel could follow it there.
func resolveIn(root, p string) (resolution, error) {
	var res resolution
	current := "/"
	// What current is, as long as the kernel could follow the path that far: a directory, missing, or something else.
	missing, notDir := false, false
	block := func(why string) {
		if res.unfollowable == "" {
			res.unfollowable = why
		}
	}
	pending := strings.Split(p, "/")
	links := 0
	for len(pending) > 0 {
		component := pending[0]
		pending = pending[1:]
		switch component {
		case "", ".":
			// The kernel looks a trailing "/" or a "." up as current itself, which must be a directory.
			if notDir {
				block(fmt.Sprintf("it goes beneath %s, which isn't a directory", current))
			}
			continue
		case "..":
			switch {
			case missing:
				block(fmt.Sprintf("it goes back up from %s, which doesn't exist", current))
			case notDir:
				block(fmt.Sprintf("it goes back up from %s, which isn't a directory", current))
			}
			res.pass(current)
			current = path.Dir(current)
			continue
		}
		res.pass(current)
		if notDir {
			block(fmt.Sprintf("it goes beneath %s, which isn't a directory", current))
		}
		next := path.Join(current, component)
		info, err := os.Lstat(filepath.Join(root, next))
		switch {
		case errors.Is(err, os.ErrNotExist):
			current, missing = next, true
		case errors.Is(err, syscall.ENOTDIR):
			current = next
		case err != nil:
			return resolution{}, err
		case info.Mode()&os.ModeSymlink != 0:
			links++
			if links > maxSymlinks {
				return resolution{}, fmt.Errorf("resolving %s: too many levels of symbolic links", p)
			}
			target, err := os.Readlink(filepath.Join(root, next))
			if err != nil {
				return resolution{}, err
			}
			if path.IsAbs(target) {
				current = "/"
			}
			pending = append(strings.Split(target, "/"), pending...)
		default:
			current, notDir = next, !info.IsDir()
		}
	}
	res.location = current
	return res, nil
}

// pass records that the resolution passed through dir, unless it is the root.
func (res *resolution) pass(dir string) {
	if dir != "/" {
		res.through = append(res.through, dir)
	}
}

// within reports whether the clean absolute path p is dir, or beneath it.
func within(p, dir string) bool { return graph.Within(p, dir) }

// idMappingName names the builder's ID mappings in a cache's directory: the digest of the UID and GID mappings, or
// "host" without any, so that a builder that maps IDs otherwise finds another directory.
func idMappingName(options define.IDMappingOptions) string {
	if len(options.UIDMap) == 0 && len(options.GIDMap) == 0 {
		return "host"
	}
	data, err := json.Marshal([][]specs.LinuxIDMapping{options.UIDMap, options.GIDMap})
	if err != nil {
		panic(err) // mappings always encode
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// hostID returns the host's ID of id in a container whose mappings are maps, or false if they map it to none.
// Without mappings, an ID is the host's.
func hostID(id uint32, maps []specs.LinuxIDMapping) (uint32, bool) {
	if len(maps) == 0 {
		return id, true
	}
	for _, m := range maps {
		if id >= m.ContainerID && uint64(id-m.ContainerID) < uint64(m.Size) {
			host := uint64(m.HostID) + uint64(id-m.ContainerID)
			if host > graph.MaxID {
				return 0, false
			}
			return uint32(host), true
		}
	}
	return 0, false
}

// digestName returns the hex digest of name, which names its directory so that neither "/" nor the name itself,
// such as a workspace's, appears in a path a step can read in its mount table.
func digestName(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// openToolCaches gives the target st the tool caches its action mounts: the workspace's own, in the build cache, or
// directories of the attempt's own, made empty, if the runner keeps none, as a worker's doesn't, or the request asks
// for them, as --no-tool-caches does. Each belongs to the rule's owner and group, as the builder's ID mappings put
// them on the host, which also choose the workspace's directory.
func (r *localRunner) openToolCaches(st *targetState, req sched.Request) error {
	caches := req.Action.ToolCaches
	if len(caches) == 0 {
		return nil
	}
	if st.runner.isolation != define.IsolationChroot {
		return fmt.Errorf("tool caches need buildah's chroot isolation, whose mounts their paths are checked against, "+
			"and steps run here with %s isolation", st.runner.isolation)
	}
	mappings := st.builder.IDMappingOptions
	persistent := r.toolCacheRoot != "" && !req.NoToolCaches
	if persistent {
		// The name chooses a cache shared by every build of the workspace, so only one load would accept does.
		if err := graph.CheckWorkspaceName(req.Workspace); err != nil {
			return fmt.Errorf("choosing the workspace's tool caches: workspace %w", err)
		}
	}
	tc := &toolCaches{}
	st.caches = tc
	for i, c := range caches {
		m := &toolCacheMount{ToolCache: c}
		var ok bool
		if m.hostUID, ok = hostID(c.Owner, mappings.UIDMap); !ok {
			return fmt.Errorf("tool cache %s: its owner, %d, is no ID that this executor's containers map", c.Label,
				c.Owner)
		}
		if m.hostGID, ok = hostID(c.Group, mappings.GIDMap); !ok {
			return fmt.Errorf("tool cache %s: its group, %d, is no ID that this executor's containers map", c.Label,
				c.Group)
		}
		var err error
		if persistent {
			env, ok := req.CacheEnvironments[c.Label]
			if !ok || env == "" {
				return fmt.Errorf("tool cache %s: the request names no environment to keep it apart for", c.Label)
			}
			m.environment = env
			m.dir, err = persistentToolCache(r.toolCacheRoot, req.Workspace, m, idMappingName(mappings))
			if errors.Is(err, errRepairRefused) {
				// A cache whose data couldn't be put back is given empty, rather than fail the attempt, and the
				// target's output says so, as does the worker's log for a worker's attempt.
				msg := fmt.Sprintf("tool cache %s: %v; giving it empty", c.Label, err)
				if r.logf != nil {
					r.logf("%s", msg)
				}
				out := io.Discard
				if st.events != nil {
					out = sched.StreamWriter{Out: st.events, Stream: cache.StreamStderr}
				}
				if st.log != nil { // recorded with the steps' output, so that a replay says it
					out = st.log.Writer(cache.StreamStderr, out)
				}
				_, _ = out.Write([]byte("vamos: warning: " + msg + "\n"))
				m.environment, m.empty = "", true
				m.dir, err = tc.tempToolCache(r.store, st.builder.ContainerID, i, m)
			}
		} else {
			m.empty = true
			m.dir, err = tc.tempToolCache(r.store, st.builder.ContainerID, i, m)
		}
		if err != nil {
			return fmt.Errorf("tool cache %s: %w", c.Label, err)
		}
		tc.mounts = append(tc.mounts, m)
	}
	return nil
}

// persistentToolCache returns the directory of the workspace's cache m in root, for the builder's ID mappings,
// mapping, and its environment, making it on first use: the label's directory, with a file that names the label,
// then the leaf for the owner, group, mappings and environment, with data/ in it,
// each made under a temporary name beside it and renamed into place, so that no attempt sees one half made.
// A rename that finds another attempt's in place lost a race, and uses the winner's.
func persistentToolCache(root, workspace string, m *toolCacheMount, mapping string) (string, error) {
	workspaceDir := filepath.Join(root, digestName(workspace))
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		return "", err
	}
	labelDir := filepath.Join(workspaceDir, digestName(m.Label))
	err := publishDir(labelDir, func(tmp string) error {
		return os.WriteFile(filepath.Join(tmp, "label"), []byte(m.Label+"\n"), 0o600)
	})
	if err != nil {
		return "", err
	}
	// One level, published with its data inside, rather than a level for the environment beneath the owner's:
	// Linux's rename replaces an empty directory, so a racing attempt could swap out one published empty.
	name := fmt.Sprintf("%d-%d-%s-%s", m.Owner, m.Group, mapping, environmentName(m.environment))
	leaf := filepath.Join(labelDir, name)
	err = publishDir(leaf, func(tmp string) error {
		return makeCacheDir(filepath.Join(tmp, "data"), m)
	})
	if err != nil {
		return "", err
	}
	data := filepath.Join(leaf, "data")
	if _, err := os.Lstat(data); errors.Is(err, os.ErrNotExist) {
		if err := repairCacheData(leaf, m); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	return data, nil
}

// errRepairRefused says that a cache's missing data couldn't be put back, as on a filesystem or kernel that refuses
// renameat2's RENAME_NOREPLACE, so that the attempt is given the cache empty.
var errRepairRefused = errors.New("its data is missing and couldn't be put back")

// renameNoReplace renames from to to, failing with EEXIST if to exists; tests replace it.
var renameNoReplace = func(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

// makeTempDir makes repairCacheData's temporary directory; tests replace it.
var makeTempDir = os.MkdirTemp

// repairHook, if set, runs before repairCacheData's rename; tests set it to order two repairs.
var repairHook func()

// repairCacheData puts back the data directory of the cache leaf, as a delete that a kill stopped can leave the leaf
// without it: made in a temporary directory beside it and renamed into place without replacing one there, since a plain
// rename would replace an empty data that another attempt, repairing it at once, has already opened; the loser uses the
// winner's. Any other failure, such as a rename refused with EINVAL or ENOSYS where the flag or the call isn't
// supported, or a leaf that can't be written, is errRepairRefused, naming its errno. The cache's own directory is never
// removed, and the temporary one is removed on every path.
func repairCacheData(leaf string, m *toolCacheMount) error {
	tmp, err := makeTempDir(leaf, ".tmp-")
	if err != nil {
		return fmt.Errorf("%w: %w", errRepairRefused, err)
	}
	defer os.RemoveAll(tmp)
	made := filepath.Join(tmp, "data")
	if err := makeCacheDir(made, m); err != nil {
		return fmt.Errorf("%w: %w", errRepairRefused, err)
	}
	if repairHook != nil {
		repairHook()
	}
	switch err := renameNoReplace(made, filepath.Join(leaf, "data")); {
	case err == nil, errors.Is(err, unix.EEXIST):
		return nil
	default:
		return fmt.Errorf("%w: %w", errRepairRefused, err)
	}
}

// environmentName names the environment env, as Request.CacheEnvironments gives it, in a cache's directory: an image
// ID as it is, its hex, or the digest of anything else, such as "scratch/linux/arm64", which holds a "/".
func environmentName(env string) string {
	if digest.Algorithm("sha256").Validate(env) == nil {
		return env
	}
	return digestName(env)
}

// environmentRecord returns env, as Request.CacheEnvironments gives it, as provenance records it: an image ID as a
// sha256: digest, as result records give image digests, and anything else, a target on scratch's
// "scratch/<platform>", as it is.
func environmentRecord(env string) string {
	if env == "" {
		return "" // a cache given empty, which no environment chose
	}
	if digest.Algorithm("sha256").Validate(env) == nil {
		return "sha256:" + env
	}
	return env
}

// publishDir makes the directory dir, if it isn't there, by making a temporary one beside it, named .tmp-*, filling
// it with fill and renaming it into place. A rename that finds dir there, which is never empty, lost a race to
// another attempt, and removes its own; any other failure is returned, naming the path.
func publishDir(dir string, fill func(tmp string) error) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".tmp-")
	if err != nil {
		return err
	}
	if err := fill(tmp); err != nil {
		return errors.Join(err, os.RemoveAll(tmp))
	}
	err = os.Rename(tmp, dir)
	if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		return os.RemoveAll(tmp)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("making %s: %w", dir, err), os.RemoveAll(tmp))
	}
	return nil
}

// makeCacheDir makes dir, a cache's data, owned by m's owner and group on the host, with mode 0755, whatever the umask.
func makeCacheDir(dir string, m *toolCacheMount) error {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	if err := os.Lchown(dir, int(m.hostUID), int(m.hostGID)); err != nil {
		return err
	}
	return os.Chmod(dir, 0o755)
}

// tempToolCache returns an empty directory of the attempt's own for its i'th cache m, in the tool-caches/ directory of
// its container's own directory, on the store's volume, which the runner deletes as the attempt ends, and which goes
// with the container otherwise.
func (tc *toolCaches) tempToolCache(store storage.Store, container string, i int, m *toolCacheMount) (string, error) {
	if tc.temp == "" {
		dir, err := store.ContainerDirectory(container)
		if err != nil {
			return "", err
		}
		tc.temp = filepath.Join(dir, toolCachesDir)
		if err := os.MkdirAll(tc.temp, 0o700); err != nil {
			return "", err
		}
	}
	dir := filepath.Join(tc.temp, strconv.Itoa(i))
	return dir, makeCacheDir(dir, m)
}

// removeTempCaches removes the directory of an attempt's temporary tool caches with removeAll, unless
// SlowToolCacheRemoval slowed it down for a test.
var removeTempCaches = func(dir string) error { return removeAll(dir) }

// SlowToolCacheRemoval makes each removal of an attempt's temporary tool caches, in this process, wait d before it
// removes them and call removed, unless it is nil, with their directory and how long the removal took, its wait
// included, once they are gone. It is for tests of what a worker's lease covers, set in the attempt's own process
// before it runs, and is never undone; outside a test binary it panics.
func SlowToolCacheRemoval(d time.Duration, removed func(dir string, took time.Duration)) {
	if !testing.Testing() {
		panic("SlowToolCacheRemoval is for tests")
	}
	removeTempCaches = func(dir string) error {
		start := time.Now()
		time.Sleep(d)
		if err := removeAll(dir); err != nil {
			return err
		}
		if removed != nil {
			removed(dir, time.Since(start))
		}
		return nil
	}
}

// remove deletes the attempt's own empty caches, if it made any.
func (tc *toolCaches) remove() error {
	if tc == nil || tc.temp == "" {
		return nil
	}
	if err := removeTempCaches(tc.temp); err != nil {
		return fmt.Errorf("removing its temporary tool caches: %w", err)
	}
	tc.temp = ""
	return nil
}

// active reports whether the target mounts tool caches.
func (tc *toolCaches) active() bool { return tc != nil && len(tc.mounts) > 0 }

// resolve resolves p in the target's root filesystem.
func (st *targetState) resolve(p string) (resolution, error) {
	return resolveIn(st.mountPoint, p)
}

// hostPath returns where location, as the container sees it, is on the host.
func (st *targetState) hostPath(location string) string {
	return filepath.Join(st.mountPoint, location)
}

// checkSystemRoots refuses a /dev, /proc or /sys that is a symbolic link, which buildah would follow from the host's
// side as it mounts its own there, where no check of a cache's path, resolved within the root filesystem, can follow.
func (st *targetState) checkSystemRoots() error {
	for _, root := range systemRoots {
		info, err := os.Lstat(st.hostPath(root))
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link, which buildah would follow from the host's side as it "+
				"mounts %s; a target that mounts tool caches needs a real %s", root, root, root)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// systemRootOf returns the system root that location, or one of through, is at or beneath, or "".
func systemRootOf(res resolution) string {
	for _, p := range append(append([]string{}, res.through...), res.location) {
		for _, root := range systemRoots {
			if within(p, root) {
				return root
			}
		}
	}
	return ""
}

// watched is a path that a cache must not overlap, or be passed through by: a bound file, a declared volume, a
// secret's file or the working directory, with what to call it.
type watched struct {
	what string // as messages name it, such as "the file /etc/hosts, which buildah binds into every run() step"
	path string // as the image or step gives it
}

// watchedPaths returns the bound files, the volumes the image declares, each cleaned before it is resolved as buildah
// cleans it, and the files of secrets.
func (st *targetState) watchedPaths(secrets []graph.Secret) []watched {
	var paths []watched
	for _, f := range boundFiles {
		paths = append(paths, watched{what: f + ", which buildah binds into run() steps", path: f})
	}
	for _, v := range st.builder.Volumes() {
		paths = append(paths, watched{what: "the volume " + v + " that the image declares", path: path.Clean(v)})
	}
	for _, s := range secrets {
		if s.File != "" {
			paths = append(paths, watched{what: fmt.Sprintf("secret %q's file %s", s.ID, s.File), path: s.File})
		}
	}
	return paths
}

// workdir returns the working directory that the next run() step gets: the last workdir()'s, or the image's.
func (st *targetState) workdir() string {
	if dir := st.builder.WorkDir(); dir != "" {
		return dir
	}
	return "/"
}

// checkCaches checks the target's caches against what buildah mounts and binds and the image declares, and each
// other, refusing a cache whose resolved location overlaps another's or one of overlapping, or which a cache path, the
// working directory or one of passing passes through on the way to its end, and a /dev, /proc or /sys that is a link.
// locate, if set, records each cache's location rather than requiring the one recorded, as before the steps.
func (st *targetState) checkCaches(overlapping, passing []watched, locate bool) error {
	tc := st.caches
	if err := st.checkSystemRoots(); err != nil {
		return err
	}
	for _, m := range tc.mounts {
		res, err := st.resolve(m.Path)
		if err != nil {
			return err
		}
		if root := systemRootOf(res); root != "" {
			return fmt.Errorf("tool cache path %s resolves through %s, to %s, where buildah mounts the host's own",
				m.Path, root, res.location)
		}
		if res.unfollowable != "" {
			return fmt.Errorf("tool cache path %s leads to %s only as Vamos resolves it, not as a run() step "+
				"would follow it: %s; mount the cache at a path that a step can reach", m.Path, res.location,
				res.unfollowable)
		}
		if locate {
			m.location = res.location
		} else if res.location != m.location {
			return fmt.Errorf("tool cache path %s now resolves to %s, not %s, since a step moved it; "+
				"mount the cache at a path that the target's steps leave alone", m.Path, res.location, m.location)
		}
	}
	var index locations
	for _, m := range tc.mounts {
		if other := index.overlapping(m.location); other != nil {
			return fmt.Errorf("tool cache paths %s and %s resolve to %s and %s, one within the other",
				other.Path, m.Path, other.location, m.location)
		}
		index.add(m)
	}
	for _, w := range overlapping {
		res, err := st.resolve(w.path)
		if err != nil {
			return err
		}
		if m := index.overlapping(res.location); m != nil {
			return fmt.Errorf("%s resolves to %s, which overlaps the tool cache at %s, mounted at %s",
				w.what, res.location, m.Path, m.location)
		}
	}
	return st.checkPassesThrough(&index, passing)
}

// locations indexes the locations of caches, so that a check of a path against them walks the path's ancestors,
// however many caches there are, rather than comparing it with each.
type locations struct {
	at    map[string]*toolCacheMount // the cache at each location
	above map[string]*toolCacheMount // a cache at or beneath each directory, the root included
}

// add adds m's location to the index.
func (l *locations) add(m *toolCacheMount) {
	if l.at == nil {
		l.at, l.above = map[string]*toolCacheMount{}, map[string]*toolCacheMount{}
	}
	l.at[m.location] = m
	for dir := range ancestry(m.location) {
		if _, ok := l.above[dir]; !ok {
			l.above[dir] = m
		}
	}
}

// within returns a cache whose location is p or holds it, or nil.
func (l *locations) within(p string) *toolCacheMount {
	for dir := range ancestry(p) {
		if m, ok := l.at[dir]; ok {
			return m
		}
	}
	return nil
}

// overlapping returns a cache whose location is p, holds it, or lies beneath it, or nil.
func (l *locations) overlapping(p string) *toolCacheMount {
	if m := l.within(p); m != nil {
		return m
	}
	return l.above[p]
}

// ancestry yields p, a clean absolute path, then each directory above it, ending with the root.
func ancestry(p string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for {
			if !yield(p) || p == "/" {
				return
			}
			p = path.Dir(p)
		}
	}
}

// checkPassesThrough refuses a cache path, the working directory or one of watched whose resolution passes through
// a cache's location before its end, its own included: what a warm cache holds could lead it elsewhere once mounted.
func (st *targetState) checkPassesThrough(index *locations, watchedPaths []watched) error {
	tc := st.caches
	// The working directory as it is, and as buildah cleans it before it enters it.
	paths := append([]watched{{what: "the working directory " + st.workdir(), path: st.workdir()}}, watchedPaths...)
	if cleaned := path.Clean(st.workdir()); cleaned != st.workdir() {
		paths = append(paths, watched{
			what: fmt.Sprintf("the working directory %s, as buildah cleans it to %s,", st.workdir(), cleaned),
			path: cleaned,
		})
	}
	for _, m := range tc.mounts {
		paths = append(paths, watched{what: "tool cache path " + m.Path, path: m.Path})
	}
	for _, w := range paths {
		res, err := st.resolve(w.path)
		if err != nil {
			return err
		}
		for _, p := range res.through {
			if m := index.within(p); m != nil {
				return fmt.Errorf("%s resolves through %s, within the tool cache at %s, whose contents could "+
					"lead it elsewhere", w.what, p, m.Path)
			}
		}
	}
	return nil
}

// checkWorkdir refuses a working directory that resolves into a cache, where relative writes would go into the cache,
// as it is or as buildah cleans it before making it, which settles a ".." before following the link it follows.
func (st *targetState) checkWorkdir() error {
	for _, dir := range []string{st.workdir(), path.Clean(st.workdir())} {
		res, err := st.resolve(dir)
		if err != nil {
			return err
		}
		what := st.workdir()
		if dir != st.workdir() {
			what = fmt.Sprintf("%s, as buildah cleans it to %s,", st.workdir(), dir)
		}
		for _, m := range st.caches.mounts {
			if within(res.location, m.location) {
				return fmt.Errorf("the working directory %s is in the tool cache at %s, mounted at %s",
					what, m.Path, m.location)
			}
		}
	}
	return nil
}

// emptyDirAt describes what is at location: whether it is absent, or an empty directory, with its device, inode and
// owner on the host.
func (st *targetState) emptyDirAt(location string) (absent, empty bool, stat *syscall.Stat_t, err error) {
	host := st.hostPath(location)
	info, err := os.Lstat(host)
	// Beneath a file there is nothing, and making the mount point there fails, naming it.
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return true, false, nil, nil
	} else if err != nil {
		return false, false, nil, err
	}
	stat, _ = info.Sys().(*syscall.Stat_t)
	if !info.IsDir() {
		return false, false, stat, nil
	}
	dir, err := os.Open(host)
	if err != nil {
		return false, false, stat, err
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); errors.Is(err, io.EOF) {
		return false, true, stat, nil
	} else if err != nil {
		return false, false, stat, err
	}
	return false, false, stat, nil
}

// beforeSteps checks the target's caches before any step, recording where each resolves, and whether an empty
// directory is there, which it may be, as one an earlier layer mounted the cache at leaves, but nothing else may.
// secrets are those of every run() step, whose files are checked for overlap only as their step runs, since an earlier
// step may move them.
func (st *targetState) beforeSteps(secrets []graph.Secret) error {
	if !st.caches.active() {
		return nil
	}
	st.caches.secrets = secrets
	if err := st.checkCaches(st.watchedPaths(nil), st.watchedPaths(secrets), true); err != nil {
		return err
	}
	for _, m := range st.caches.mounts {
		absent, empty, stat, err := st.emptyDirAt(m.location)
		if err != nil {
			return err
		}
		switch {
		case absent:
		case !empty:
			return fmt.Errorf("the image already holds something at tool cache path %s, at %s, which the cache "+
				"would hide; mount the cache at another path", m.Path, m.location)
		default:
			m.existed, m.dev, m.ino = true, stat.Dev, stat.Ino
		}
	}
	return nil
}

// prepare makes the mount points just before the first run() step: once the working directory is checked and each
// cache path resolves where it did and holds nothing but the empty directory it held, it makes the missing parents as
// the image's user, as workdir() does, and the mount point itself, and gives it, made or kept, the cache's owner and
// group and mode 0755.
func (st *targetState) prepare() error {
	if err := st.checkWorkdir(); err != nil {
		return err
	}
	for _, m := range st.caches.mounts {
		res, err := st.resolve(m.Path)
		if err != nil {
			return err
		}
		if root := systemRootOf(res); root != "" {
			return fmt.Errorf("tool cache path %s now resolves through %s, to %s, where buildah mounts the host's "+
				"own, since a step moved it", m.Path, root, res.location)
		}
		if res.location != m.location {
			return fmt.Errorf("tool cache path %s now resolves to %s, not %s, since a step moved it; "+
				"mount the cache at a path that the target's steps leave alone", m.Path, res.location, m.location)
		}
		absent, empty, stat, err := st.emptyDirAt(m.location)
		if err != nil {
			return err
		}
		switch {
		case absent && !m.existed:
		case empty && m.existed && stat.Dev == m.dev && stat.Ino == m.ino:
		case absent:
			return fmt.Errorf("a step removed the empty directory at tool cache path %s, at %s, before the first "+
				"run() step; leave the cache's path alone", m.Path, m.location)
		default:
			return fmt.Errorf("a step put something at tool cache path %s, at %s, before the first run() step; "+
				"make the cache's parent, not the cache's path, before it", m.Path, m.location)
		}
		if absent {
			mode := os.FileMode(0o755)
			if parent := path.Dir(m.location); parent != "/" {
				if err := st.builder.EnsureContainerPathAs(parent, st.builder.User(), &mode); err != nil {
					return fmt.Errorf("making tool cache path %s: %w", m.Path, err)
				}
			}
			if err := os.Mkdir(st.hostPath(m.location), 0o755); err != nil {
				return fmt.Errorf("making tool cache path %s: %w", m.Path, err)
			}
		}
		if err := os.Lchown(st.hostPath(m.location), int(m.hostUID), int(m.hostGID)); err != nil {
			return fmt.Errorf("tool cache %s: giving its mount point its owner and group: %w", m.Label, err)
		}
		if err := os.Chmod(st.hostPath(m.location), 0o755); err != nil {
			return fmt.Errorf("tool cache %s: %w", m.Label, err)
		}
	}
	st.caches.prepared = true
	return nil
}

// checkMountPoints refuses a cache's location that is no longer an empty directory with the cache's owner and group,
// as a step that made something there while nothing was mounted, or an add() above it, would leave it.
func (st *targetState) checkMountPoints() error {
	for _, m := range st.caches.mounts {
		_, empty, stat, err := st.emptyDirAt(m.location)
		if err != nil {
			return err
		}
		if !empty || stat == nil || stat.Uid != m.hostUID || stat.Gid != m.hostGID {
			return fmt.Errorf("tool cache path %s, at %s, is no longer an empty directory owned by the cache's owner "+
				"and group, %d:%d, as a step left it while nothing was mounted there", m.Path, m.location, m.Owner,
				m.Group)
		}
	}
	return nil
}

// beforeRun checks the target's caches before a run() step given secrets, whose files must not overlap a cache,
// preparing their mount points before the first, and returns the step's mounts: a read-write bind of each cache at its
// location, which buildah follows no link to, rather than a --mount in RunOptions.RunMounts, which buildah would make
// an overlay it discards.
func (st *targetState) beforeRun(secrets []graph.Secret) ([]specs.Mount, error) {
	if !st.caches.active() {
		return nil, nil
	}
	if !st.caches.prepared {
		if err := st.prepare(); err != nil {
			return nil, err
		}
	}
	// The working directory first: a workdir() in a cache makes something at its mount point too.
	if err := st.checkWorkdir(); err != nil {
		return nil, err
	}
	if err := st.checkCaches(st.watchedPaths(secrets), st.watchedPaths(st.caches.secrets), false); err != nil {
		return nil, err
	}
	if err := st.checkMountPoints(); err != nil {
		return nil, err
	}
	var mounts []specs.Mount
	for _, m := range st.caches.mounts {
		mounts = append(mounts, specs.Mount{
			Destination: m.location, Type: define.TypeBind, Source: m.dir, Options: []string{"rbind", "rw"},
		})
	}
	return mounts, nil
}

// afterSteps checks the target's caches once its steps have run, before a layer's image is committed or a task's
// output collected: each cache path still resolves to its location, an empty directory with the cache's owner and
// group, the working directory isn't in one, and nothing passes through one.
func (st *targetState) afterSteps() error {
	if !st.caches.active() {
		return nil
	}
	if err := st.checkWorkdir(); err != nil {
		return err
	}
	// Where each path leads first, as before a run() step: a step that made an ancestor a link would otherwise have
	// the mount point inspected through it.
	if err := st.checkCaches(st.watchedPaths(nil), st.watchedPaths(st.caches.secrets), false); err != nil {
		return err
	}
	if st.caches.prepared {
		return st.checkMountPoints()
	}
	return nil
}

// checkInto refuses what, a path a step writes to or output is collected from, that resolves at or beneath a cache.
func (st *targetState) checkInto(what, p string) error {
	if !st.caches.active() {
		return nil
	}
	res, err := st.resolve(p)
	if err != nil {
		return err
	}
	for _, m := range st.caches.mounts {
		if within(res.location, m.location) {
			return fmt.Errorf("%s %s resolves to %s, in the tool cache at %s; what is there stays in the cache",
				what, p, res.location, m.Path)
		}
	}
	return nil
}
