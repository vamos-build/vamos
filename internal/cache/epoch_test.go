package cache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// openEpochDirectory opens a Directory in dir, closed when the test ends.
func openEpochDirectory(t *testing.T, dir string) *Directory {
	t.Helper()
	d, err := OpenDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// cacheEpoch returns d's generation and epoch, failing the test if either can't be had.
func cacheEpoch(t *testing.T, d *Directory) (uint64, string) {
	t.Helper()
	generation, epoch, err := d.CacheEpoch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !ValidCacheEpoch(epoch) {
		t.Fatalf("CacheEpoch = %q; want 32 lowercase hex digits", epoch)
	}
	return generation, epoch
}

// clearResults advances d's generation, as a prune does.
func clearResults(t *testing.T, d *Directory) {
	t.Helper()
	if _, err := d.ClearResults(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// epochEntries returns the names in dir of epoch directories and their temporary directories.
func epochEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), epochPrefix) {
			names = append(names, e.Name())
		}
	}
	return names
}

// gate is a test hook's pause: it holds a step until released, once reached.
type gate struct {
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate {
	return &gate{reached: make(chan struct{}), release: make(chan struct{})}
}

// hold signals that the step was reached and waits for its release, the first time only.
func (g *gate) hold() {
	first := false
	g.once.Do(func() { first = true })
	if first {
		close(g.reached)
		<-g.release
	}
}

// holdAt returns a hook that holds step of generation at g, and passes every other.
func holdAt(step string, generation uint64, g *gate) func(string, uint64) error {
	return func(s string, gen uint64) error {
		if s == step && gen == generation {
			g.hold()
		}
		return nil
	}
}

// TestCacheEpochSurvivesReopening checks that a directory's cache epoch is the same once it is closed and opened
// again, as a coordinator restart does, and on every call meanwhile.
func TestCacheEpochSurvivesReopening(t *testing.T) {
	dir := t.TempDir()
	d, err := OpenDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	generation, epoch := cacheEpoch(t, d)
	if _, again := cacheEpoch(t, d); again != epoch {
		t.Errorf("a second call gives %s; want %s", again, epoch)
	}
	testCloseDirectory(t, d)
	d = openEpochDirectory(t, dir)
	if g, again := cacheEpoch(t, d); g != generation || again != epoch {
		t.Errorf("reopened, CacheEpoch = %d, %s; want %d, %s", g, again, generation, epoch)
	}
}

// testCloseDirectory closes d, failing the test if it can't.
func testCloseDirectory(t *testing.T, d *Directory) {
	t.Helper()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCacheEpochHandlesAgree checks that two handles making a new directory's epoch at once, both past the point of
// finding none, read one epoch, leave no temporary directory, and agree again on the new epoch after a prune.
func TestCacheEpochHandlesAgree(t *testing.T) {
	dir := t.TempDir()
	a, b := openEpochDirectory(t, dir), openEpochDirectory(t, dir)
	for generation := range uint64(2) {
		epochs := racingEpochs(t, generation, a, b)
		if epochs[0] != epochs[1] {
			t.Errorf("at generation %d, the handles read %s and %s; want one epoch", generation, epochs[0], epochs[1])
		}
		if want := []string{fmt.Sprintf("epoch-%d", generation)}; !slices.Equal(epochEntries(t, dir), want) {
			t.Errorf("at generation %d, the directory holds %v; want %v", generation, epochEntries(t, dir), want)
		}
		clearResults(t, a)
	}
}

// racingEpochs has each of handles make the epoch of generation at once, holding each before its rename until all
// have written theirs, and returns what each read.
func racingEpochs(t *testing.T, generation uint64, handles ...*Directory) []string {
	t.Helper()
	var arrived sync.WaitGroup
	arrived.Add(len(handles))
	release := make(chan struct{})
	for _, d := range handles {
		var once sync.Once
		d.epochHook = func(step string, gen uint64) error {
			if step == "rename" && gen == generation {
				once.Do(func() {
					arrived.Done()
					<-release
				})
			}
			return nil
		}
	}
	epochs := make([]string, len(handles))
	errs := make([]error, len(handles))
	var done sync.WaitGroup
	for i, d := range handles {
		done.Go(func() {
			var g uint64
			g, epochs[i], errs[i] = d.CacheEpoch(context.Background())
			if errs[i] == nil && g != generation {
				errs[i] = fmt.Errorf("generation %d; want %d", g, generation)
			}
		})
	}
	arrived.Wait()
	close(release)
	done.Wait()
	for _, d := range handles {
		d.epochHook = nil
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("handle %d: %v", i, err)
		}
	}
	return epochs
}

// TestCacheEpochDamaged checks that an epoch directory whose ID is missing or malformed, as a crash before its flush
// can leave it, gives ErrNoCacheEpoch with the confirmed generation and is left as it is, even when two handles find it
// at once, so that neither publishes an epoch of its own for the generation.
func TestCacheEpochDamaged(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
	}{
		{name: "missing", id: ""},
		{name: "malformed", id: "not an epoch"},
		{name: "uppercase", id: strings.Repeat("A", 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, b := openEpochDirectory(t, dir), openEpochDirectory(t, dir)
			clearResults(t, a)
			testMakeEpochDir(t, a.epochPath(1), tc.id)
			var wg sync.WaitGroup
			errs := make([]error, 2)
			generations := make([]uint64, 2)
			for i, d := range []*Directory{a, b} {
				wg.Go(func() { generations[i], _, errs[i] = d.CacheEpoch(context.Background()) })
			}
			wg.Wait()
			for i, err := range errs {
				if !errors.Is(err, ErrNoCacheEpoch) || !errors.Is(err, errDamagedEpoch) || generations[i] != 1 {
					t.Errorf("handle %d: CacheEpoch = %d, %v; want 1 and a damaged epoch", i, generations[i], err)
				}
				if tc.id == "" && err != nil && !strings.Contains(err.Error(), "is empty") {
					t.Errorf("handle %d: %v; want it to say the ID is empty", i, err)
				}
				if err != nil && !strings.Contains(err.Error(), a.epochPath(1)) {
					t.Errorf("handle %d: %v; want it to name the directory", i, err)
				}
			}
			if data, err := os.ReadFile(filepath.Join(a.epochPath(1), epochIDFile)); err != nil ||
				string(data) != tc.id {
				t.Errorf("the damaged ID is now %q, %v; want %q left as it was", data, err, tc.id)
			}
			// The next prune makes a new epoch, whose maker removes the damaged one.
			clearResults(t, a)
			if g, _ := cacheEpoch(t, b); g != 2 {
				t.Errorf("after a prune, the generation is %d; want 2", g)
			}
			if want := []string{"epoch-2"}; !slices.Equal(epochEntries(t, dir), want) {
				t.Errorf("after a prune, the directory holds %v; want %v", epochEntries(t, dir), want)
			}
		})
	}
}

// testMakeEpochDir makes the epoch directory dir holding id.
func testMakeEpochDir(t *testing.T, dir, id string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, epochIDFile), []byte(id), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestCacheEpochRemovedByAPruneStartsOver checks that a handle whose epoch's files a prune and a newer creator
// remove while it reads them, leaving it no ID, starts over at the new generation rather than calling it damaged.
func TestCacheEpochRemovedByAPruneStartsOver(t *testing.T) {
	dir := t.TempDir()
	a, b := openEpochDirectory(t, dir), openEpochDirectory(t, dir)
	_, old := cacheEpoch(t, a)
	g := newGate()
	a.epochHook = holdAt("read", 0, g)
	type result struct {
		generation uint64
		epoch      string
		err        error
	}
	done := make(chan result)
	go func() {
		generation, epoch, err := a.CacheEpoch(context.Background())
		done <- result{generation, epoch, err}
	}()
	<-g.reached
	clearResults(t, b)
	// A newer creator removing the earlier generation's directory has removed its ID, but not yet the directory.
	if err := os.Remove(filepath.Join(a.epochPath(0), epochIDFile)); err != nil {
		t.Fatal(err)
	}
	close(g.release)
	r := <-done
	if r.err != nil || r.generation != 1 || r.epoch == old || !ValidCacheEpoch(r.epoch) {
		t.Errorf("CacheEpoch = %d, %q, %v; want generation 1 with a new epoch", r.generation, r.epoch, r.err)
	}
	if _, epoch := cacheEpoch(t, b); epoch != r.epoch {
		t.Errorf("the other handle reads %s; want %s", epoch, r.epoch)
	}
}

// TestCacheEpochFlushes checks that the record directory is flushed before an epoch is returned, by the handle that
// made it and by one that found it, and that the made epoch's own directory is flushed before its rename.
func TestCacheEpochFlushes(t *testing.T) {
	dir := t.TempDir()
	a, b := openEpochDirectory(t, dir), openEpochDirectory(t, dir)
	var mu sync.Mutex
	var synced []string
	var renamed bool
	record := func(path string) error {
		mu.Lock()
		defer mu.Unlock()
		if renamed && strings.Contains(filepath.Base(path), ".tmp-") {
			synced = append(synced, "temporary directory after its rename")
		}
		synced = append(synced, path)
		return nil
	}
	a.sync, b.sync = record, record
	a.epochHook = func(step string, _ uint64) error {
		if step == "rename" {
			mu.Lock()
			if !slices.ContainsFunc(synced, func(p string) bool { return strings.Contains(p, "epoch-0.tmp-") }) {
				synced = append(synced, "rename before the temporary directory was flushed")
			}
			renamed = true
			mu.Unlock()
		}
		return nil
	}
	cacheEpoch(t, a)
	mu.Lock()
	if len(synced) != 2 || !strings.Contains(synced[0], "epoch-0.tmp-") || synced[1] != dir {
		t.Errorf("the maker flushed %v; want its temporary directory, then %s", synced, dir)
	}
	synced = nil
	mu.Unlock()
	cacheEpoch(t, b)
	if !slices.Equal(synced, []string{dir}) {
		t.Errorf("a handle that found the epoch flushed %v; want %s", synced, dir)
	}
	// A failed flush returns no epoch, and the next call tries it again.
	clearResults(t, a)
	failing := func(path string) error {
		if path == dir {
			return syscall.EIO
		}
		return nil
	}
	b.sync = failing
	if generation, epoch, err := b.CacheEpoch(t.Context()); !errors.Is(err, ErrNoCacheEpoch) || epoch != "" ||
		generation != 1 {
		t.Errorf("with a failing flush, CacheEpoch = %d, %q, %v; want 1 and ErrNoCacheEpoch", generation, epoch, err)
	}
	b.sync = record
	cacheEpoch(t, b)
}

// TestCacheEpochPersistentENOENT checks that a step that fails with ENOENT while the generation stays is tried again a
// few times, and then gives ErrNoCacheEpoch with the generation rather than loop forever.
func TestCacheEpochPersistentENOENT(t *testing.T) {
	d := openEpochDirectory(t, t.TempDir())
	tries := 0
	d.epochHook = func(step string, _ uint64) error {
		if step == "write" {
			tries++
			return fmt.Errorf("writing: %w", fs.ErrNotExist)
		}
		return nil
	}
	generation, epoch, err := d.CacheEpoch(t.Context())
	if !errors.Is(err, ErrNoCacheEpoch) || epoch != "" || generation != 0 {
		t.Errorf("CacheEpoch = %d, %q, %v; want 0 and ErrNoCacheEpoch", generation, epoch, err)
	}
	if tries != epochTries {
		t.Errorf("it tried %d times; want %d", tries, epochTries)
	}
	if entries := epochEntries(t, d.dir); len(entries) != 0 {
		t.Errorf("the directory holds %v; want no epoch and no temporary directory", entries)
	}
}

// TestCacheEpochCancelled checks that a cancelled context ends CacheEpoch at once.
func TestCacheEpochCancelled(t *testing.T) {
	d := openEpochDirectory(t, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := d.CacheEpoch(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("CacheEpoch = %v; want %v", err, context.Canceled)
	}
}

// TestCacheEpochRemovesEarlierLeftovers checks that the handle that makes a generation's epoch removes what earlier
// generations left, a crash's temporary directory included, while two handles racing to make the current one both
// succeed, and that a removal that fails is reported and the epoch still returned.
func TestCacheEpochRemovesEarlierLeftovers(t *testing.T) {
	dir := t.TempDir()
	a, b := openEpochDirectory(t, dir), openEpochDirectory(t, dir)
	cacheEpoch(t, a)
	testMakeEpochDir(t, filepath.Join(dir, "epoch-0.tmp-crashed"), "")
	clearResults(t, a)
	epochs := racingEpochs(t, 1, a, b)
	if epochs[0] != epochs[1] {
		t.Errorf("the handles read %s and %s; want one epoch", epochs[0], epochs[1])
	}
	if want := []string{"epoch-1"}; !slices.Equal(epochEntries(t, dir), want) {
		t.Errorf("the directory holds %v; want %v", epochEntries(t, dir), want)
	}
	// A removal that fails is reported, and left for a later call.
	clearResults(t, a)
	var warned []error
	a.SetWarn(func(err error) { warned = append(warned, err) })
	a.removeAll = func(string) error { return syscall.EBUSY }
	if generation, _ := cacheEpoch(t, a); generation != 2 {
		t.Errorf("the generation is %d; want 2", generation)
	}
	// Each call tries again, but reports the failure once for the epoch.
	cacheEpoch(t, a)
	if len(warned) != 1 || !errors.Is(warned[0], syscall.EBUSY) {
		t.Errorf("warned %v; want one EBUSY", warned)
	}
	if want := []string{"epoch-1", "epoch-2"}; !slices.Equal(epochEntries(t, dir), want) {
		t.Errorf("the directory holds %v; want %v", epochEntries(t, dir), want)
	}
	// Once removing works again, the handle's next call removes what is left.
	a.removeAll = os.RemoveAll
	cacheEpoch(t, a)
	if want := []string{"epoch-2"}; !slices.Equal(epochEntries(t, dir), want) {
		t.Errorf("once removing works, the directory holds %v; want %v", epochEntries(t, dir), want)
	}
}

// TestCacheEpochCreatorPausedAcrossAPrune checks that a creator paused while a prune and a newer creator remove its
// temporary directory starts over at the new generation and reads the newer creator's epoch.
func TestCacheEpochCreatorPausedAcrossAPrune(t *testing.T) {
	dir := t.TempDir()
	a, b := openEpochDirectory(t, dir), openEpochDirectory(t, dir)
	g := newGate()
	a.epochHook = holdAt("write", 0, g)
	type result struct {
		generation uint64
		epoch      string
		err        error
	}
	done := make(chan result)
	go func() {
		generation, epoch, err := a.CacheEpoch(context.Background())
		done <- result{generation, epoch, err}
	}()
	<-g.reached
	clearResults(t, b)
	_, newer := cacheEpoch(t, b)
	close(g.release)
	r := <-done
	if r.err != nil || r.generation != 1 || r.epoch != newer {
		t.Errorf("CacheEpoch = %d, %q, %v; want 1, %s", r.generation, r.epoch, r.err, newer)
	}
	if want := []string{"epoch-1"}; !slices.Equal(epochEntries(t, dir), want) {
		t.Errorf("the directory holds %v; want %v", epochEntries(t, dir), want)
	}
}

// TestCacheEpochGenerationMoves checks that an epoch found or made for a generation that a prune moves on meanwhile is
// never returned: the call starts over and makes the new generation's.
func TestCacheEpochGenerationMoves(t *testing.T) {
	for _, step := range []string{"read", "rename"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			a, b := openEpochDirectory(t, dir), openEpochDirectory(t, dir)
			var old string
			if step == "read" {
				// An existing epoch, found across a prune, is checked again and replaced.
				_, old = cacheEpoch(t, a)
			}
			g := newGate()
			a.epochHook = holdAt(step, 0, g)
			type result struct {
				generation uint64
				epoch      string
				err        error
			}
			done := make(chan result)
			go func() {
				generation, epoch, err := a.CacheEpoch(context.Background())
				done <- result{generation, epoch, err}
			}()
			<-g.reached
			clearResults(t, b)
			close(g.release)
			r := <-done
			if r.err != nil || r.generation != 1 || r.epoch == old {
				t.Errorf("CacheEpoch = %d, %q, %v; want 1 with an epoch other than %q", r.generation, r.epoch, r.err,
					old)
			}
			if _, epoch := cacheEpoch(t, b); epoch != r.epoch {
				t.Errorf("the other handle reads %s; want %s", epoch, r.epoch)
			}
			if want := []string{"epoch-1"}; !slices.Equal(epochEntries(t, dir), want) {
				t.Errorf("the directory holds %v; want %v", epochEntries(t, dir), want)
			}
		})
	}
}

// TestCacheEpochNewForEachGeneration checks that clearing results gives a new epoch, that a generation advanced
// without one, as an earlier release's prune does, gives a new one too, and that a new directory's differs.
func TestCacheEpochNewForEachGeneration(t *testing.T) {
	dir := t.TempDir()
	d := openEpochDirectory(t, dir)
	seen := map[string]bool{}
	_, epoch := cacheEpoch(t, d)
	seen[epoch] = true
	clearResults(t, d)
	if generation, epoch := cacheEpoch(t, d); generation != 1 || seen[epoch] {
		t.Errorf("after clearing results, CacheEpoch = %d, %s; want 1 and a new epoch", generation, epoch)
	} else {
		seen[epoch] = true
	}
	// An earlier release's prune writes the next generation alone.
	if err := os.WriteFile(filepath.Join(dir, "generation"), []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if generation, epoch := cacheEpoch(t, d); generation != 2 || seen[epoch] {
		t.Errorf("after an earlier release's prune, CacheEpoch = %d, %s; want 2 and a new epoch", generation, epoch)
	} else {
		seen[epoch] = true
	}
	if _, epoch := cacheEpoch(t, openEpochDirectory(t, t.TempDir())); seen[epoch] {
		t.Errorf("a new directory's epoch %s is one already seen", epoch)
	}
}

// TestCacheEpochRestored checks that a whole directory restored to an earlier generation names the epoch it had then,
// and that a prune after the restore gives an epoch new to both.
func TestCacheEpochRestored(t *testing.T) {
	dir := t.TempDir()
	d, err := OpenDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, first := cacheEpoch(t, d)
	snapshot := t.TempDir()
	testCopyDir(t, dir, snapshot)
	clearResults(t, d)
	_, second := cacheEpoch(t, d)
	testCloseDirectory(t, d)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	testCopyDir(t, snapshot, dir)
	d = openEpochDirectory(t, dir)
	if generation, epoch := cacheEpoch(t, d); generation != 0 || epoch != first {
		t.Errorf("restored, CacheEpoch = %d, %s; want 0, %s", generation, epoch, first)
	}
	clearResults(t, d)
	if generation, epoch := cacheEpoch(t, d); generation != 1 || epoch == first || epoch == second {
		t.Errorf("pruned after the restore, CacheEpoch = %d, %s; want 1 and an epoch other than %s and %s",
			generation, epoch, first, second)
	}
}

// testCopyDir copies the regular files and directories under from to to.
func testCopyDir(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		if e.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !e.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestCacheEpochErrors checks that a brief failure to make an epoch, such as ENOSPC, gives ErrNoCacheEpoch with the
// confirmed generation and the next call succeeds, while an unreadable generation is an error of its own.
func TestCacheEpochErrors(t *testing.T) {
	dir := t.TempDir()
	d := openEpochDirectory(t, dir)
	clearResults(t, d)
	full := true
	d.epochHook = func(step string, _ uint64) error {
		if step == "write" && full {
			return syscall.ENOSPC
		}
		return nil
	}
	generation, epoch, err := d.CacheEpoch(t.Context())
	if !errors.Is(err, ErrNoCacheEpoch) || !errors.Is(err, syscall.ENOSPC) || generation != 1 || epoch != "" {
		t.Errorf("on a full disk, CacheEpoch = %d, %q, %v; want 1 and ErrNoCacheEpoch", generation, epoch, err)
	}
	if entries := epochEntries(t, dir); len(entries) != 0 {
		t.Errorf("on a full disk, the directory holds %v; want nothing", entries)
	}
	full = false
	if generation, _ := cacheEpoch(t, d); generation != 1 {
		t.Errorf("once there is space, the generation is %d; want 1", generation)
	}
	if err := os.WriteFile(filepath.Join(dir, "generation"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.CacheEpoch(t.Context()); err == nil || errors.Is(err, ErrNoCacheEpoch) {
		t.Errorf("with an unreadable generation, CacheEpoch = %v; want an error other than ErrNoCacheEpoch", err)
	}
}

// TestCacheEpochDamagedFiles checks that an epoch whose ID is not a regular file, or longer than an ID, is damaged,
// read no further than an ID and a byte, and left as it is, and that an epoch directory without an ID, while the
// generation stays, gives ErrNoCacheEpoch after a few tries rather than an epoch of its own.
func TestCacheEpochDamagedFiles(t *testing.T) {
	for _, tc := range []struct {
		name    string
		make    func(t *testing.T, path string)
		damaged bool
	}{
		{name: "a directory", damaged: true, make: func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a FIFO", damaged: true, make: func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "oversized", damaged: true, make: func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(strings.Repeat("a", 1<<20)), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a symbolic link", damaged: true, make: func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "id")
			if err := os.WriteFile(target, []byte(strings.Repeat("a", 32)), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "absent", make: func(*testing.T, string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := openEpochDirectory(t, t.TempDir())
			dir := d.epochPath(0)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.make(t, filepath.Join(dir, epochIDFile))
			generation, epoch, err := d.CacheEpoch(t.Context())
			if !errors.Is(err, ErrNoCacheEpoch) || errors.Is(err, errDamagedEpoch) != tc.damaged || generation != 0 ||
				epoch != "" {
				t.Errorf("CacheEpoch = %d, %q, %v; want 0, ErrNoCacheEpoch, damaged %v", generation, epoch, err,
					tc.damaged)
			}
			if err != nil && len(err.Error()) > 1000 {
				t.Errorf("the error holds %d bytes; want it bounded", len(err.Error()))
			}
			if want := []string{"epoch-0"}; !slices.Equal(epochEntries(t, d.dir), want) {
				t.Errorf("the directory holds %v; want %v left as it was", epochEntries(t, d.dir), want)
			}
		})
	}
}

// TestCacheEpochRecreatedEarlierRemoved checks that a call that makes an earlier generation's epoch after a newer
// call has removed what earlier generations left, as one that read the generation before a prune does, removes it
// once it finds the newer generation's epoch, which it did not make, whether the newer call was on another handle or
// on its own, which has already flushed the newer epoch.
func TestCacheEpochRecreatedEarlierRemoved(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%v", shared), func(t *testing.T) {
			dir := t.TempDir()
			a := openEpochDirectory(t, dir)
			b := a
			if !shared {
				b = openEpochDirectory(t, dir)
			}
			g := newGate()
			a.epochHook = holdAt("read", 0, g)
			type result struct {
				generation uint64
				epoch      string
				err        error
			}
			done := make(chan result)
			go func() {
				generation, epoch, err := a.CacheEpoch(context.Background())
				done <- result{generation, epoch, err}
			}()
			<-g.reached
			clearResults(t, b)
			_, newer := cacheEpoch(t, b)
			close(g.release)
			r := <-done
			if r.err != nil || r.generation != 1 || r.epoch != newer {
				t.Errorf("CacheEpoch = %d, %q, %v; want 1, %s", r.generation, r.epoch, r.err, newer)
			}
			if want := []string{"epoch-1"}; !slices.Equal(epochEntries(t, dir), want) {
				t.Errorf("the directory holds %v; want %v", epochEntries(t, dir), want)
			}
		})
	}
}

// TestCacheEpochStaleRemovalRetried checks that an earlier generation's epoch that a call made after the newer one's
// cleanup, and then failed to remove, is removed by a later call on the same handle.
func TestCacheEpochStaleRemovalRetried(t *testing.T) {
	dir := t.TempDir()
	d := openEpochDirectory(t, dir)
	g := newGate()
	d.epochHook = holdAt("read", 0, g)
	busy := true
	d.removeAll = func(path string) error {
		if busy && filepath.Base(path) == "epoch-0" {
			busy = false
			return syscall.EBUSY
		}
		return os.RemoveAll(path)
	}
	done := make(chan error)
	go func() {
		_, _, err := d.CacheEpoch(context.Background())
		done <- err
	}()
	<-g.reached
	clearResults(t, d)
	cacheEpoch(t, d) // generation 1's, which removes nothing earlier yet
	close(g.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cacheEpoch(t, d)
	if want := []string{"epoch-1"}; !slices.Equal(epochEntries(t, dir), want) {
		t.Errorf("the directory holds %v; want %v", epochEntries(t, dir), want)
	}
}

// TestCacheEpochLinkedDirectory checks that an epoch directory that is a symbolic link, as to an earlier generation's,
// is damaged rather than followed, so that a generation never names another's epoch.
func TestCacheEpochLinkedDirectory(t *testing.T) {
	dir := t.TempDir()
	d := openEpochDirectory(t, dir)
	_, earlier := cacheEpoch(t, d)
	clearResults(t, d)
	if err := os.Symlink(d.epochPath(0), d.epochPath(1)); err != nil {
		t.Fatal(err)
	}
	generation, epoch, err := d.CacheEpoch(t.Context())
	if !errors.Is(err, ErrNoCacheEpoch) || !errors.Is(err, errDamagedEpoch) || generation != 1 || epoch != "" {
		t.Errorf("CacheEpoch = %d, %q, %v; want 1 and a damaged epoch, not %s", generation, epoch, err, earlier)
	}
}

// TestCacheEpochCleanupWarnedAfterAFailedFlush checks that a cleanup failure is reported for an epoch whose first
// flush failed, since no cleanup ran then to report it.
func TestCacheEpochCleanupWarnedAfterAFailedFlush(t *testing.T) {
	dir := t.TempDir()
	d := openEpochDirectory(t, dir)
	cacheEpoch(t, d)
	clearResults(t, d)
	var warned []error
	d.SetWarn(func(err error) { warned = append(warned, err) })
	d.sync = func(string) error { return syscall.EIO }
	if _, _, err := d.CacheEpoch(t.Context()); !errors.Is(err, ErrNoCacheEpoch) {
		t.Fatalf("with a failing flush, CacheEpoch = %v; want ErrNoCacheEpoch", err)
	}
	d.sync = syncDir
	d.removeAll = func(string) error { return syscall.EBUSY }
	cacheEpoch(t, d)
	if len(warned) != 1 || !errors.Is(warned[0], syscall.EBUSY) {
		t.Errorf("warned %v; want the EBUSY once", warned)
	}
}
