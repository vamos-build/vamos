package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/vamos-build/vamos/internal/graph"
	"github.com/vamos-build/vamos/internal/remote"
	"github.com/vamos-build/vamos/internal/run"
	"github.com/vamos-build/vamos/internal/sched"
	"github.com/vamos-build/vamos/internal/testenv"

	"go.podman.io/storage"
	"golang.org/x/sys/unix"
)

// fakeAttemptEnv, in a test binary's environment, makes it run as a fake attempt, which needs no buildah: it writes
// the attempt input it reads to <dir>/<attempt>.json in the directory the variable names, makes the tree a runner
// would below its tool cache root, with a marker of the attempt, waits while <dir>/hold-<attempt> exists, and reports
// a failure, which the fake coordinator takes.
const fakeAttemptEnv = "VAMOS_TEST_FAKE_ATTEMPT"

// fakeAttemptFromEnv runs a fake attempt if fakeAttemptEnv is set, and reports whether it did.
func fakeAttemptFromEnv() bool {
	dir := os.Getenv(fakeAttemptEnv)
	if dir == "" {
		return false
	}
	var input run.AttemptInput
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if input.ToolCacheRoot != "" {
		data := filepath.Join(input.ToolCacheRoot, "workspace", "data")
		if err := os.MkdirAll(data, 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := os.WriteFile(filepath.Join(data, input.Attempt), nil, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	data, _ := json.Marshal(input)
	if err := os.WriteFile(filepath.Join(dir, input.Attempt+".json"), data, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "hold-"+input.Attempt)); err != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	report := remote.AttemptReport{Failure: sched.FailureOf(errors.New("a fake attempt"))}
	_ = json.NewEncoder(os.Stdout).Encode(run.AttemptLine{Report: &report})
	return true
}

// fakeCoordinator is a coordinator's worker-facing side that hands out the assignments a test queues, renews every
// lease, and keeps the reports; its registrations carry the epoch regEpoch.
type fakeCoordinator struct {
	queue chan []byte

	mu       sync.Mutex
	regEpoch string
	regs     int
	stale    map[string]bool // attempts whose heartbeat it answers as stale
	reported map[string]bool
}

func newFakeCoordinator(regEpoch string) *fakeCoordinator {
	return &fakeCoordinator{queue: make(chan []byte, 16), regEpoch: regEpoch, stale: map[string]bool{},
		reported: map[string]bool{}}
}

func (c *fakeCoordinator) Register(context.Context, remote.WorkerInfo) (remote.Registration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.regs++
	return remote.Registration{ID: "w", Instance: "i", Lease: 10 * time.Second, Heartbeat: time.Second,
		CacheEpoch: c.regEpoch}, nil
}

func (c *fakeCoordinator) NextAssignment(ctx context.Context, _ string) ([]byte, error) {
	select {
	case body := <-c.queue:
		return body, nil
	case <-ctx.Done():
		return nil, nil
	}
}

func (c *fakeCoordinator) Heartbeat(_ context.Context, id string, _ remote.Heartbeat) (remote.HeartbeatAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stale[id] {
		return remote.HeartbeatAnswer{}, remote.ErrStaleAttempt
	}
	return remote.HeartbeatAnswer{Clock: time.Now()}, nil
}

func (c *fakeCoordinator) Events(context.Context, string, remote.AttemptEvents) error { return nil }

func (c *fakeCoordinator) Report(_ context.Context, id string, _ remote.AttemptReport) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reported[id] = true
	return nil
}

// assign queues a.
func (c *fakeCoordinator) assign(t *testing.T, a remote.Assignment) {
	t.Helper()
	if a.Lease == 0 {
		a.Lease = 10 * time.Second
	}
	body, err := json.Marshal(a)
	testenv.Must(t, err)
	c.queue <- append(body, '\n')
}

// epochs are valid cache epochs for the tests.
var (
	epochA = strings.Repeat("a", 32)
	epochB = strings.Repeat("b", 32)
	epochC = strings.Repeat("c", 32)
)

// cachingRequest returns a request of the workspace com.acme.shop that mounts one cache, with its environment.
func cachingRequest() *sched.Request {
	return &sched.Request{Action: &sched.Action{Kind: sched.KindTask,
		ToolCaches: []graph.ToolCache{{Path: "/cache", Label: "//:tool"}}},
		Workspace: "com.acme.shop", CacheEnvironments: map[string]string{"//:tool": "scratch/linux/amd64"}}
}

// cachingWorker is a worker started with --tool-caches against a fakeCoordinator, whose attempts are fake ones.
type cachingWorker struct {
	w      *Worker
	c      *fakeCoordinator
	dir    string // where its fake attempts write their inputs
	log    *syncLog
	cancel context.CancelFunc
	done   chan struct{}
}

// syncLog is a worker's log that a test reads.
type syncLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startCachingWorker starts a worker with --tool-caches whose graph root is graphRoot against c, each of configure
// changing its tool caches before its cleanup loop starts, and whose cleanup loop tries again every 20ms unless
// configure says otherwise; it stops when the test ends, or when stop is called.
func startCachingWorker(t *testing.T, c *fakeCoordinator, graphRoot string, configure ...func(*Worker, *toolCaches),
) *cachingWorker {
	t.Helper()
	server := httptest.NewServer((&remote.Server{Workers: c}).Handler())
	t.Cleanup(server.Close)
	dir := t.TempDir()
	exe, err := os.Executable()
	testenv.Must(t, err)
	log := &syncLog{}
	w, err := New(Config{
		Coordinator: server.URL,
		Store:       storage.StoreOptions{GraphRoot: graphRoot, RunRoot: t.TempDir(), GraphDriverName: "vfs"},
		Capacity:    4,
		ToolCaches:  true,
		CgroupRoot:  testenv.CgroupRoot(t),
		Log:         log,
		Child: func(ctx context.Context) *exec.Cmd {
			cmd := exec.CommandContext(ctx, exe)
			cmd.Env = append(os.Environ(), fakeAttemptEnv+"="+dir)
			return cmd
		},
	})
	if err != nil {
		testenv.Unavailable(t, "containing attempts", err)
	}
	cw := &cachingWorker{w: w, c: c, dir: dir, log: log, done: make(chan struct{})}
	w.configureToolCaches = func(tc *toolCaches) {
		tc.interval = 20 * time.Millisecond
		for _, f := range configure {
			f(w, tc)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cw.cancel = cancel
	go func() {
		defer close(cw.done)
		_ = w.Run(ctx)
	}()
	t.Cleanup(cw.stop)
	return cw
}

// stop stops the worker and waits for its Run to return.
func (cw *cachingWorker) stop() {
	cw.cancel()
	<-cw.done
}

// input waits for the input the attempt id's subprocess got.
func (cw *cachingWorker) input(t *testing.T, id string) run.AttemptInput {
	t.Helper()
	var input run.AttemptInput
	waitUntil(t, "attempt "+id+" to start", func() bool {
		data, err := os.ReadFile(filepath.Join(cw.dir, id+".json"))
		return err == nil && json.Unmarshal(data, &input) == nil
	})
	return input
}

// reported waits for the attempt id to be reported.
func (cw *cachingWorker) reported(t *testing.T, id string) {
	t.Helper()
	waitUntil(t, "attempt "+id+" to be reported", func() bool {
		cw.c.mu.Lock()
		defer cw.c.mu.Unlock()
		return cw.c.reported[id]
	})
}

// root returns the worker's root of tool caches, once its Run has made it.
func (cw *cachingWorker) root(t *testing.T) string {
	t.Helper()
	var root string
	waitUntil(t, "the worker's tool caches", func() bool {
		cw.w.mu.Lock()
		defer cw.w.mu.Unlock()
		if cw.w.tc != nil {
			root = cw.w.tc.root
		}
		return root != ""
	})
	return root
}

// waitUntil waits for cond, for at most ten seconds, failing the test with what it waited for otherwise.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited too long for %s", what)
		}
	}
}

// exists reports whether path exists.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// entries returns the names in dir, none if it is missing.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	testenv.Must(t, err)
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

// TestWorkerToolCacheEpochs checks the tool cache root each assignment's subprocess gets from a worker started with
// --tool-caches: an epoch's directory for a request that mounts caches with their environments, kept by the next
// attempt of the epoch, a new epoch's, which sets the earlier aside, and, for a restored store's earlier epoch, a
// fresh tree; and nothing, creating nothing, for a request that mounts none, one whose environments were dropped for
// size, whose epoch still retires the earlier one, a push, one without an epoch, as from a coordinator from before
// epochs, and one whose epoch isn't 32 lowercase hex digits, which moves nothing.
func TestWorkerToolCacheEpochs(t *testing.T) {
	c := newFakeCoordinator("")
	cw := startCachingWorker(t, c, filepath.Join(t.TempDir(), "storage"))
	root := cw.root(t)
	steps := []struct {
		name     string
		epoch    string
		request  *sched.Request
		push     bool
		wantRoot string // "" for empty caches
		// left lists what the root holds once the attempt has been reported and the cleanup loop has had its turn.
		left []string
		// marks lists the attempts whose markers the epoch's tree holds after it: a fresh tree holds its own alone.
		marks []string
	}{
		{name: "a1", epoch: epochA, request: cachingRequest(), wantRoot: epochA, left: []string{epochA},
			marks: []string{"a1"}},
		{name: "a2", epoch: epochA, request: cachingRequest(), wantRoot: epochA, left: []string{epochA},
			marks: []string{"a1", "a2"}},
		{name: "mountless", epoch: epochA, request: &sched.Request{Action: &sched.Action{Kind: sched.KindTask},
			Workspace: "com.acme.shop"}, left: []string{epochA}},
		{name: "no epoch", request: cachingRequest(), left: []string{epochA}},
		{name: "dotdot", epoch: "..", request: cachingRequest(), left: []string{epochA}},
		{name: "uppercase", epoch: strings.Repeat("A", 32), request: cachingRequest(), left: []string{epochA}},
		{name: "b1", epoch: epochB, request: cachingRequest(), wantRoot: epochB, left: []string{epochB},
			marks: []string{"b1"}},
		{name: "restored", epoch: epochA, request: cachingRequest(), wantRoot: epochA, left: []string{epochA},
			marks: []string{"restored"}},
		{name: "dropped", epoch: epochC, request: &sched.Request{Action: cachingRequest().Action,
			Workspace: "com.acme.shop"}},
		{name: "push", epoch: epochB, push: true},
	}
	for _, s := range steps {
		a := remote.Assignment{Attempt: s.name, Request: s.request, CacheEpoch: s.epoch}
		if s.push {
			a.Push = &remote.PushWork{Mode: remote.ModePush}
		}
		c.assign(t, a)
		input := cw.input(t, s.name)
		want := ""
		if s.wantRoot != "" {
			want = filepath.Join(root, s.wantRoot)
		}
		if input.ToolCacheRoot != want {
			t.Errorf("attempt %s got the tool cache root %q; want %q", s.name, input.ToolCacheRoot, want)
		}
		cw.reported(t, s.name)
		if s.wantRoot != "" {
			if got := entries(t, filepath.Join(root, s.wantRoot, "workspace", "data")); !slices.Equal(got, s.marks) {
				t.Errorf("after %s, the epoch's tree holds %v; want %v", s.name, got, s.marks)
			}
		}
		waitUntil(t, fmt.Sprintf("the root to hold %v after %s", s.left, s.name), func() bool {
			return slices.Equal(entries(t, root), s.left)
		})
	}
	waitUntil(t, "the trash to be deleted", func() bool {
		matches, _ := filepath.Glob(root + ".trash-*")
		return len(matches) == 0
	})
}

// TestWorkerSetsAsideOnRegistration checks that a worker that the pool sends no work, as a full worker that a healthy
// peer's builds pass by, sets its old caches aside once restarted, from the epoch its registration carries; and that
// a registration without one, as from a coordinator from before epochs, sets nothing aside, until a push, its first
// assignment, carries one.
func TestWorkerSetsAsideOnRegistration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		regEpoch string
		push     bool
	}{
		{name: "registration", regEpoch: epochB},
		{name: "push", push: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graphRoot := filepath.Join(t.TempDir(), "storage")
			tcs, err := newToolCaches(graphRoot, nil, func(string, ...any) {})
			testenv.Must(t, err)
			old := filepath.Join(tcs.root, epochA, "workspace", "data")
			testenv.Must(t, os.MkdirAll(old, 0o755))
			c := newFakeCoordinator(tc.regEpoch)
			cw := startCachingWorker(t, c, graphRoot)
			if tc.push {
				waitUntil(t, "the worker to register", func() bool {
					c.mu.Lock()
					defer c.mu.Unlock()
					return c.regs > 0
				})
				time.Sleep(100 * time.Millisecond) // turns of the cleanup loop, which keeps what no epoch retires
				if !exists(old) {
					t.Fatal("the old epoch's caches went with a registration that carries no epoch")
				}
				c.assign(t, remote.Assignment{Attempt: "push", Push: &remote.PushWork{Mode: remote.ModePush},
					CacheEpoch: epochB})
				cw.reported(t, "push")
			}
			waitUntil(t, "the old epoch's caches to go", func() bool {
				return !exists(filepath.Dir(filepath.Dir(old)))
			})
		})
	}
}

// TestWorkerPinsAnEarlierAssignment checks that an attempt's epoch is pinned from the moment it is chosen, though its
// goroutine is held until a later assignment of another epoch is chosen, so that the later epoch's tree, current, and
// the earlier one's, pinned, are both left intact, and that the earlier one is set aside once its attempt ends.
func TestWorkerPinsAnEarlierAssignment(t *testing.T) {
	c := newFakeCoordinator("")
	gate := make(chan struct{})
	cw := startCachingWorker(t, c, filepath.Join(t.TempDir(), "storage"), func(w *Worker, _ *toolCaches) {
		w.beforeAttempt = func(id string) {
			if id == "early" {
				<-gate
			}
		}
	})
	root := cw.root(t)
	testenv.Must(t, os.MkdirAll(filepath.Join(root, epochA, "workspace", "data"), 0o755))
	c.assign(t, remote.Assignment{Attempt: "early", Request: cachingRequest(), CacheEpoch: epochA})
	c.assign(t, remote.Assignment{Attempt: "late", Request: cachingRequest(), CacheEpoch: epochB})
	if input := cw.input(t, "late"); input.ToolCacheRoot != filepath.Join(root, epochB) {
		t.Errorf("the late attempt got %q", input.ToolCacheRoot)
	}
	cw.reported(t, "late")
	time.Sleep(100 * time.Millisecond) // turns of the cleanup loop
	if !exists(filepath.Join(root, epochA)) || !exists(filepath.Join(root, epochB)) {
		t.Fatalf("the root holds %v; want both epochs", entries(t, root))
	}
	close(gate)
	if input := cw.input(t, "early"); input.ToolCacheRoot != filepath.Join(root, epochA) {
		t.Errorf("the early attempt got %q", input.ToolCacheRoot)
	}
	cw.reported(t, "early")
	waitUntil(t, "the early epoch to be set aside", func() bool {
		return slices.Equal(entries(t, root), []string{epochB})
	})
}

// TestOlderWorkerDecodesNewFields checks that an assignment and a registration that carry a cache epoch and cache
// environments decode for a worker from before them, which ignores them.
func TestOlderWorkerDecodesNewFields(t *testing.T) {
	a, err := json.Marshal(remote.Assignment{Attempt: "a", Request: cachingRequest(), CacheEpoch: epochA})
	testenv.Must(t, err)
	var older struct {
		Attempt string `json:"attempt"`
		Request *struct {
			Workspace string `json:"workspace"`
		} `json:"request"`
	}
	if err := json.Unmarshal(a, &older); err != nil || older.Attempt != "a" || older.Request.Workspace == "" {
		t.Errorf("an older worker decodes %s as %+v, %v", a, older, err)
	}
	reg, err := json.Marshal(remote.Registration{ID: "w", Lease: time.Second, CacheEpoch: epochA})
	testenv.Must(t, err)
	var olderReg struct {
		ID    string        `json:"id"`
		Lease time.Duration `json:"lease"`
	}
	if err := json.Unmarshal(reg, &olderReg); err != nil || olderReg.ID != "w" || olderReg.Lease != time.Second {
		t.Errorf("an older worker decodes %s as %+v, %v", reg, olderReg, err)
	}
}

// fakeCgroups are cgroups a test scripts: the IDs listed, which are populated, whose kill fails, and which can't be
// removed.
type fakeCgroups struct {
	mu          sync.Mutex
	listed      []string
	listErr     error
	populated   map[string]bool
	killErr     map[string]error
	removeErr   map[string]error
	killed      map[string]int
	removed     map[string]bool
	killEmpties map[string]bool // a kill of these empties them
	// emptyAfter holds how many times more a cgroup reads as populated once it is killed, before it empties, as a
	// killed cgroup's processes take a moment to exit.
	emptyAfter map[string]int
}

func newFakeCgroups() *fakeCgroups {
	return &fakeCgroups{populated: map[string]bool{}, killErr: map[string]error{}, removeErr: map[string]error{},
		killed: map[string]int{}, removed: map[string]bool{}, killEmpties: map[string]bool{},
		emptyAfter: map[string]int{}}
}

func (f *fakeCgroups) ops() cgroupOps {
	return cgroupOps{
		list: func() ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Clone(f.listed), f.listErr
		},
		kill: func(id string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.killed[id]++
			if err := f.killErr[id]; err != nil {
				return err
			}
			if f.killEmpties[id] {
				f.populated[id] = false
			}
			return nil
		},
		populate: func(id string) (bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if n, ok := f.emptyAfter[id]; ok && f.killed[id] > 0 {
				if n <= 0 {
					f.populated[id] = false
				}
				f.emptyAfter[id] = n - 1
			}
			return f.populated[id], nil
		},
		remove: func(id string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if err := f.removeErr[id]; err != nil {
				return err
			}
			f.removed[id] = true
			f.listed = slices.DeleteFunc(f.listed, func(l string) bool { return l == id })
			return nil
		},
	}
}

// set changes the fake cgroups under their lock.
func (f *fakeCgroups) set(change func(*fakeCgroups)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// testToolCaches returns tool caches in a directory of the test's own, whose cgroups are cg, logging to log.
func testToolCaches(t *testing.T, cg *fakeCgroups, log *syncLog) *toolCaches {
	t.Helper()
	tc, err := newToolCaches(filepath.Join(t.TempDir(), "storage"), nil, func(format string, args ...any) {
		fmt.Fprintf(log, format+"\n", args...)
	})
	testenv.Must(t, err)
	tc.cgroups = cg.ops()
	tc.killSettle = 100 * time.Millisecond
	testenv.Must(t, os.MkdirAll(tc.root, 0o700))
	return tc
}

// makeEpoch makes the tree of epoch in tc's root, as an attempt would.
func makeEpoch(t *testing.T, tc *toolCaches, epoch string) {
	t.Helper()
	testenv.Must(t, os.MkdirAll(filepath.Join(tc.root, epoch, "workspace", "data"), 0o755))
}

// assignment returns an assignment of epoch that mounts a cache.
func assignment(id, epoch string) *remote.Assignment {
	return &remote.Assignment{Attempt: id, Request: cachingRequest(), CacheEpoch: epoch}
}

// TestPinHeldWhileACgroupHoldsProcesses checks that an epoch a running attempt uses is kept until the attempt ends, a
// fenced one included, and, after it ends, while a kill that sticks, or whose write fails, leaves its cgroup subtree
// populated, the cleanup loop writing the kill again each time; and that it is released, and the epoch set aside,
// once the subtree is empty and gone, though only an empty child cgroup kept it.
func TestPinHeldWhileACgroupHoldsProcesses(t *testing.T) {
	cg, log := newFakeCgroups(), &syncLog{}
	tc := testToolCaches(t, cg, log)
	ctx := t.Context()
	root, pinned := tc.choose(assignment("x", epochA))
	if !pinned || root != filepath.Join(tc.root, epochA) {
		t.Fatalf("choose = %q, %v", root, pinned)
	}
	tc.track("x", epochA)
	makeEpoch(t, tc, epochA)
	tc.choose(&remote.Assignment{Attempt: "y", CacheEpoch: epochB, Push: &remote.PushWork{}})
	tc.pass(ctx)
	if !exists(filepath.Join(tc.root, epochA)) {
		t.Fatal("the epoch of a running attempt was set aside")
	}
	// The attempt ends, fenced, with its kill stuck, then its kill write failing, then an empty child cgroup kept.
	cg.set(func(f *fakeCgroups) {
		f.populated["x"] = true
		f.killErr["x"] = syscall.EIO
	})
	tc.ended("x")
	if more := tc.pass(ctx); !more || !exists(filepath.Join(tc.root, epochA)) {
		t.Fatalf("pass = %v with the root holding %v; want the epoch kept and more to do", more, entries(t, tc.root))
	}
	cg.set(func(f *fakeCgroups) { delete(f.killErr, "x") })
	if more := tc.pass(ctx); !more || !exists(filepath.Join(tc.root, epochA)) {
		t.Fatalf("with the kill stuck, pass = %v; want the epoch kept and more to do", more)
	}
	cg.set(func(f *fakeCgroups) {
		f.populated["x"] = false
		f.removeErr["x"] = syscall.EBUSY // an empty child is left, which the next removal takes from the bottom
	})
	if more := tc.pass(ctx); !more || !exists(filepath.Join(tc.root, epochA)) {
		t.Fatalf("with its cgroup not yet removed, pass = %v; want the epoch kept", more)
	}
	cg.set(func(f *fakeCgroups) { delete(f.removeErr, "x") })
	tc.pass(ctx)
	if exists(filepath.Join(tc.root, epochA)) {
		t.Errorf("the epoch is kept once its attempt's cgroup is gone: the root holds %v", entries(t, tc.root))
	}
	cg.mu.Lock()
	kills := cg.killed["x"]
	cg.mu.Unlock()
	if kills < 2 {
		t.Errorf("the kill was written %d times; want it written again", kills)
	}
	if !strings.Contains(log.String(), "attempt x") {
		t.Errorf("the log says %q; want it to name the attempt whose cgroup is left", log)
	}
}

// TestMountlessAttemptPinsNothing checks that an attempt that mounts no cache, or gets empty caches, as one that asks
// for them or whose workspace name isn't valid, pins nothing, and
// that one whose goroutine ended without a cgroup, as one whose cgroup couldn't be made or whose lease was lost before
// it ran, releases its pin as it ends.
func TestMountlessAttemptPinsNothing(t *testing.T) {
	tc := testToolCaches(t, newFakeCgroups(), &syncLog{})
	mountless := &remote.Assignment{Attempt: "m", Request: &sched.Request{Action: &sched.Action{Kind: sched.KindTask},
		Workspace: "com.acme.shop"}, CacheEpoch: epochA}
	clean := assignment("c", epochA)
	clean.Request.NoToolCaches = true
	unnamed := assignment("u", epochA)
	unnamed.Request.Workspace = "" // which the subprocess gives empty caches
	malformed := assignment("x", epochA)
	malformed.Request.Workspace = "../x"
	for _, a := range []*remote.Assignment{mountless, clean, unnamed, malformed} {
		if root, pinned := tc.choose(a); root != "" || pinned {
			t.Errorf("%s: choose = %q, %v; want nothing pinned", a.Attempt, root, pinned)
		}
	}
	if _, pinned := tc.choose(assignment("p", epochA)); !pinned {
		t.Fatal("an attempt that mounts a cache pinned nothing")
	}
	tc.track("p", epochA)
	tc.ended("p") // its cgroup was never made, or is gone
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if len(tc.pins) != 0 || len(tc.tracked) != 0 {
		t.Errorf("pins %v, tracked %v; want none", tc.pins, tc.tracked)
	}
}

// TestReservedEpochGivesEmptyCaches checks that while the cleanup loop moves an epoch aside, an assignment of it, as
// after a restore, gets empty caches though the epoch becomes current, and that the epoch's next attempt, once the
// move is done, gets a fresh tree.
func TestReservedEpochGivesEmptyCaches(t *testing.T) {
	tc := testToolCaches(t, newFakeCgroups(), &syncLog{})
	makeEpoch(t, tc, epochA)
	tc.choose(assignment("b", epochB))
	renaming, release := make(chan struct{}), make(chan struct{})
	tc.rename = func(from, to string) error {
		if filepath.Base(from) == epochA {
			close(renaming)
			<-release
		}
		return os.Rename(from, to)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tc.pass(context.Background())
	}()
	<-renaming
	if root, _ := tc.choose(assignment("restored", epochA)); root != "" {
		t.Errorf("an assignment of a reserved epoch got %q; want empty caches", root)
	}
	close(release)
	<-done
	if root, pinned := tc.choose(assignment("next", epochA)); root != filepath.Join(tc.root, epochA) || !pinned {
		t.Errorf("once the move is done, choose = %q, %v; want the epoch's root", root, pinned)
	}
	if exists(filepath.Join(tc.root, epochA)) {
		t.Error("the moved epoch's old tree is still there")
	}
}

// TestEpochCurrentAfterTheListingKept checks that an epoch that becomes current between the cleanup loop's listing and
// its move is kept, while the others are set aside.
func TestEpochCurrentAfterTheListingKept(t *testing.T) {
	tc := testToolCaches(t, newFakeCgroups(), &syncLog{})
	makeEpoch(t, tc, epochA)
	makeEpoch(t, tc, epochC)
	tc.choose(assignment("b", epochB))
	tc.listed = func() { tc.choose(&remote.Assignment{Attempt: "c", CacheEpoch: epochC, Push: &remote.PushWork{}}) }
	tc.pass(t.Context())
	if got := entries(t, tc.root); !slices.Equal(got, []string{epochC}) {
		t.Errorf("the root holds %v; want the epoch that became current alone", got)
	}
}

// TestRenameFailingDeletesInPlace checks that an epoch that can't be moved aside, as on a full disk, is deleted in
// place, reserved meanwhile, so that an assignment of it gets empty caches; that a delete that fails keeps the
// reservation, retried on the timer though the epoch has become current again, as after a restore, whose assignment
// still gets empty caches; and that persistent caching resumes once a retry finishes.
func TestRenameFailingDeletesInPlace(t *testing.T) {
	log := &syncLog{}
	tc := testToolCaches(t, newFakeCgroups(), log)
	makeEpoch(t, tc, epochA)
	tc.choose(assignment("b", epochB))
	tc.rename = func(string, string) error { return syscall.ENOSPC }
	deleting, release := make(chan struct{}), make(chan struct{})
	var fail sync.Once
	tc.removeAll = func(_ context.Context, path string) error {
		failed := false
		fail.Do(func() {
			close(deleting)
			<-release
			failed = true
		})
		if failed {
			return syscall.EIO
		}
		return os.RemoveAll(path)
	}
	done := make(chan bool)
	go func() { done <- tc.pass(context.Background()) }()
	<-deleting
	if root, _ := tc.choose(assignment("during", epochA)); root != "" {
		t.Errorf("an assignment of an epoch being deleted in place got %q; want empty caches", root)
	}
	close(release)
	if more := <-done; !more {
		t.Error("a failed delete left nothing to do")
	}
	// A restore makes the epoch current again while its delete waits to be tried again.
	if root, _ := tc.choose(assignment("restored", epochA)); root != "" {
		t.Errorf("an assignment of an epoch whose delete failed got %q; want empty caches", root)
	}
	tc.pass(context.Background())
	if root, pinned := tc.choose(assignment("resumed", epochA)); root != filepath.Join(tc.root, epochA) || !pinned {
		t.Errorf("once the retry finished, choose = %q, %v; want the epoch's root", root, pinned)
	}
	if !strings.Contains(log.String(), "no space") || !strings.Contains(log.String(), "input/output error") {
		t.Errorf("the log says %q; want the failed rename and delete", log)
	}
}

// TestLeftoverCgroupsBlockSettingAside checks that the cleanup loop sets nothing aside while a cgroup an earlier run
// left still holds processes, though only in its descendants, killing it again on the timer and logging, or while
// the cgroups can't be listed; that a listing never counts the cgroups of this run's attempts, one tracked but not
// yet made among them; and that it resumes once the leftover is empty and removed.
func TestLeftoverCgroupsBlockSettingAside(t *testing.T) {
	cg, log := newFakeCgroups(), &syncLog{}
	tc := testToolCaches(t, cg, log)
	makeEpoch(t, tc, epochA)
	tc.choose(assignment("b", epochB))
	tc.track("ours", "")
	tc.track("being-made", "")
	cg.set(func(f *fakeCgroups) {
		f.listErr = syscall.EIO
		f.listed = []string{"ours", "leftover"}
		f.populated["ours"] = true
		f.populated["leftover"] = true // its processes are in a descendant, which the subtree's events count
	})
	ctx := t.Context()
	if more := tc.pass(ctx); !more || !exists(filepath.Join(tc.root, epochA)) {
		t.Fatal("a listing that failed didn't block setting aside")
	}
	cg.set(func(f *fakeCgroups) { f.listErr = nil })
	if more := tc.pass(ctx); !more || !exists(filepath.Join(tc.root, epochA)) {
		t.Fatal("a populated leftover didn't block setting aside")
	}
	cg.mu.Lock()
	if cg.killed["ours"] != 0 || cg.killed["being-made"] != 0 || cg.killed["leftover"] == 0 {
		t.Errorf("killed %v; want the leftover alone", cg.killed)
	}
	cg.mu.Unlock()
	cg.set(func(f *fakeCgroups) { f.killEmpties["leftover"] = true })
	tc.pass(ctx)
	if exists(filepath.Join(tc.root, epochA)) {
		t.Error("setting aside didn't resume once the leftover was gone")
	}
	if !strings.Contains(log.String(), "listing attempts' cgroups") ||
		!strings.Contains(log.String(), "leftover of an earlier run still hold processes") {
		t.Errorf("the log says %q; want the failed listing and the blocking leftover", log)
	}
}

// TestCleanupLoop checks the cleanup loop as Run starts it: it deletes the trash of its own root that a killed delete
// left, and never a sibling worker's, though their graph roots share a parent; an attempt of an older epoch that ends
// wakes it while it is idle; and it starts nothing once its context has ended.
func TestCleanupLoop(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "with [brackets]*") // as a glob would misread
	mine, err := newToolCaches(filepath.Join(parent, "one"), nil, func(string, ...any) {})
	testenv.Must(t, err)
	theirs, err := newToolCaches(filepath.Join(parent, "two"), nil, func(string, ...any) {})
	testenv.Must(t, err)
	if mine.root == theirs.root || filepath.Dir(mine.root) != filepath.Dir(theirs.root) {
		t.Fatalf("the roots %s and %s; want two beside each other", mine.root, theirs.root)
	}
	for _, tc := range []*toolCaches{mine, theirs} {
		testenv.Must(t, os.MkdirAll(tc.root+".trash-killed", 0o755))
	}
	cg := newFakeCgroups()
	mine.cgroups = cg.ops()
	mine.interval = time.Hour // only a wake turns the loop
	makeEpoch(t, mine, epochA)
	mine.choose(assignment("old", epochA))
	mine.track("old", epochA)
	mine.choose(assignment("new", epochB))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mine.cleanup(ctx)
	}()
	waitUntil(t, "its own trash to go", func() bool { return !exists(mine.root + ".trash-killed") })
	if !exists(theirs.root + ".trash-killed") {
		t.Error("the sibling worker's trash went")
	}
	time.Sleep(50 * time.Millisecond)
	if !exists(filepath.Join(mine.root, epochA)) {
		t.Fatal("a pinned epoch was set aside")
	}
	mine.ended("old")
	waitUntil(t, "the older epoch to go once its attempt ended", func() bool {
		return !exists(filepath.Join(mine.root, epochA))
	})
	cancel()
	<-done
	makeEpoch(t, mine, epochC)
	mine.signal()
	time.Sleep(50 * time.Millisecond)
	if !exists(filepath.Join(mine.root, epochC)) {
		t.Error("the cleanup loop set an epoch aside after its context ended")
	}
}

// TestSlowCleanupHoldsNoAssignment checks that slow listing and deleting never hold up choosing an attempt's caches.
func TestSlowCleanupHoldsNoAssignment(t *testing.T) {
	tc := testToolCaches(t, newFakeCgroups(), &syncLog{})
	makeEpoch(t, tc, epochA)
	tc.choose(assignment("b", epochB))
	deleting, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	tc.removeAll = func(_ context.Context, path string) error {
		once.Do(func() {
			close(deleting)
			<-release
		})
		return os.RemoveAll(path)
	}
	listing := make(chan struct{})
	tc.listed = func() { close(listing) }
	done := make(chan struct{})
	go func() {
		defer close(done)
		tc.pass(context.Background())
	}()
	<-listing
	<-deleting
	chosen := make(chan string)
	go func() {
		root, _ := tc.choose(assignment("c", epochC))
		chosen <- root
	}()
	select {
	case root := <-chosen:
		if root != filepath.Join(tc.root, epochC) {
			t.Errorf("choose = %q", root)
		}
	case <-time.After(5 * time.Second):
		t.Error("a slow delete held up choosing an attempt's caches")
	}
	close(release)
	<-done
}

// TestGraphRootResolution checks that a graph root that is missing is made with mode 0700, that one reached through a
// symbolic link under another parent finds the caches of its target, and that one that can't be resolved turns
// caching off with a log.
func TestGraphRootResolution(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing", "storage")
	tc, err := newToolCaches(missing, nil, nil)
	testenv.Must(t, err)
	if info, err := os.Stat(missing); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the missing graph root is %v, %v; want it made with mode 0700", info, err)
	}
	link := filepath.Join(t.TempDir(), "link")
	testenv.Must(t, os.Symlink(missing, link))
	linked, err := newToolCaches(link, nil, nil)
	testenv.Must(t, err)
	if linked.root != tc.root {
		t.Errorf("through a link, the root is %s; want %s", linked.root, tc.root)
	}
	spelled, err := newToolCaches(filepath.Join(dir, "missing", ".", "storage")+"/", nil, nil)
	testenv.Must(t, err)
	if spelled.root != tc.root {
		t.Errorf("spelled differently, the root is %s; want %s", spelled.root, tc.root)
	}
	file := filepath.Join(dir, "file")
	testenv.Must(t, os.WriteFile(file, nil, 0o600))
	if _, err := newToolCaches(filepath.Join(file, "storage"), nil, nil); err == nil {
		t.Error("a graph root under a file resolved")
	}
	// A worker whose graph root can't be resolved keeps no caches, and says why.
	c := newFakeCoordinator(epochA)
	cw := startCachingWorker(t, c, filepath.Join(file, "storage"))
	waitUntil(t, "the worker to say it keeps no caches", func() bool {
		return strings.Contains(cw.log.String(), "keeping no tool caches")
	})
}

// TestInPlaceDeleteLeftover checks that an epoch whose tree an in-place delete, stopped by a kill, left without its
// data is kept while it is current, and given to its next attempt, whose runner puts the data back.
func TestInPlaceDeleteLeftover(t *testing.T) {
	tc := testToolCaches(t, newFakeCgroups(), &syncLog{})
	testenv.Must(t, os.MkdirAll(filepath.Join(tc.root, epochA, "workspace"), 0o755))
	if root, pinned := tc.choose(assignment("restored", epochA)); root != filepath.Join(tc.root, epochA) || !pinned {
		t.Errorf("choose = %q, %v; want the epoch's root", root, pinned)
	}
	tc.pass(t.Context())
	if !exists(filepath.Join(tc.root, epochA, "workspace")) {
		t.Error("the current epoch's partial tree was set aside")
	}
}

// TestCgroupTreeRemoval checks, on real cgroups, that an attempt's cgroup with an empty child is removed from the
// bottom up, as the cleanup loop removes an unpinned attempt's cgroup handed to it, or an earlier run's leftover,
// while another attempt's cgroup is left alone.
func TestCgroupTreeRemoval(t *testing.T) {
	c, err := newContainment(testenv.CgroupRoot(t))
	if err != nil {
		testenv.Unavailable(t, "containing attempts", err)
	}
	for _, id := range []string{"handed", "other"} {
		f, err := c.create(id)
		testenv.Must(t, err)
		f.Close()
	}
	t.Cleanup(func() { _ = c.removeTree("other") })
	testenv.Must(t, os.Mkdir(filepath.Join(c.path("handed"), "child"), 0o755))
	if err := c.remove("handed"); err == nil {
		t.Fatal("a cgroup with a child was removed whole")
	}
	tc := &toolCaches{cgroups: containmentOps(c), logf: func(string, ...any) {}, tracked: map[string]string{
		"handed": "", "other": ""}, handed: map[string]bool{}, pins: map[string]int{}, wake: make(chan struct{}, 1)}
	tc.ended("handed")
	if exists(c.path("handed")) {
		t.Error("the handed cgroup and its empty child are still there")
	}
	if !exists(c.path("other")) {
		t.Error("another attempt's cgroup was removed")
	}
	// An earlier run's leftover with an empty child is removed too.
	f, err := c.create("leftover")
	testenv.Must(t, err)
	f.Close()
	testenv.Must(t, os.Mkdir(filepath.Join(c.path("leftover"), "child"), 0o755))
	tc.leftovers, tc.scan, tc.reserved = map[string]bool{}, true, map[string]bool{}
	if blocked, _ := tc.checkLeftovers(t.Context(), noWait); blocked || exists(c.path("leftover")) {
		t.Errorf("checkLeftovers = %v with the leftover there %v; want it removed", blocked, exists(c.path("leftover")))
	}
}

// TestRemoveUntilStops checks that a delete the cleanup loop makes stops once its context ends, leaving the rest for
// the next start, so that the worker's shutdown never waits for a large delete.
func TestRemoveUntilStops(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "trash")
	testenv.Must(t, os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := removeUntil(ctx, dir); !errors.Is(err, context.Canceled) || !exists(dir) {
		t.Errorf("removeUntil = %v with the tree there %v; want it stopped", err, exists(dir))
	}
	testenv.Must(t, removeUntil(t.Context(), dir))
	if exists(dir) {
		t.Error("removeUntil left the tree")
	}
}

// TestRemoveUntilDeepTree checks that a delete the cleanup loop makes removes a tree deeper than a path can name, as
// nested node_modules can make, which a delete by full paths would fail on every try.
func TestRemoveUntilDeepTree(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "trash")
	testenv.Must(t, os.Mkdir(dir, 0o755))
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	testenv.Must(t, err)
	name := strings.Repeat("d", 250)
	for range 20 { // 20 levels of 251 bytes, past PATH_MAX
		testenv.Must(t, unix.Mkdirat(fd, name, 0o755))
		next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		testenv.Must(t, err)
		testenv.Must(t, unix.Close(fd))
		fd = next
	}
	testenv.Must(t, unix.Close(fd))
	testenv.Must(t, removeUntil(t.Context(), dir))
	if exists(dir) {
		t.Error("the deep tree is still there")
	}
}

// TestRemoveUntilFollowsNoLink checks that a delete the cleanup loop makes removes a symbolic link, at its root or
// within, as it is, a dangling one included, and never what it points to.
func TestRemoveUntilFollowsNoLink(t *testing.T) {
	outside := t.TempDir()
	marker := filepath.Join(outside, "marker")
	testenv.Must(t, os.WriteFile(marker, nil, 0o644))
	dir := t.TempDir()
	root := filepath.Join(dir, "linked-root")
	testenv.Must(t, os.Symlink(outside, root))
	tree := filepath.Join(dir, "tree")
	testenv.Must(t, os.MkdirAll(filepath.Join(tree, "workspace"), 0o755))
	testenv.Must(t, os.Symlink(outside, filepath.Join(tree, "workspace", "link")))
	testenv.Must(t, os.Symlink(filepath.Join(dir, "absent"), filepath.Join(tree, "dangling")))
	dangling := filepath.Join(dir, "dangling-root")
	testenv.Must(t, os.Symlink(filepath.Join(dir, "absent"), dangling))
	for _, path := range []string{root, tree, dangling} {
		testenv.Must(t, removeUntil(t.Context(), path))
		if exists(path) {
			t.Errorf("%s is still there", path)
		}
	}
	if !exists(marker) {
		t.Error("a delete followed a link and removed what it points to")
	}
}

// stoppingContext is a context whose Err reports it cancelled after it was asked after times times.
type stoppingContext struct {
	context.Context
	mu    sync.Mutex
	after int
}

func (c *stoppingContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.after <= 0 {
		return context.Canceled
	}
	c.after--
	return nil
}

// TestRemoveUntilStopsPartway checks that a delete stops partway once its context ends, within a single workspace, as
// an epoch of one workspace holds it, and that the next delete removes the rest.
func TestRemoveUntilStopsPartway(t *testing.T) {
	epoch := filepath.Join(t.TempDir(), epochA)
	data := filepath.Join(epoch, "workspace", "label", "leaf", "data")
	testenv.Must(t, os.MkdirAll(data, 0o755))
	for i := range 50 {
		testenv.Must(t, os.WriteFile(filepath.Join(data, fmt.Sprint(i)), nil, 0o644))
	}
	ctx := &stoppingContext{Context: t.Context(), after: 20}
	if err := removeUntil(ctx, epoch); !errors.Is(err, context.Canceled) {
		t.Fatalf("removeUntil = %v; want it stopped", err)
	}
	if left := entries(t, data); len(left) == 0 || len(left) == 50 {
		t.Errorf("the data holds %d entries; want the delete stopped partway", len(left))
	}
	testenv.Must(t, removeUntil(t.Context(), epoch))
	if exists(epoch) {
		t.Error("the next delete left the epoch")
	}
}

// TestEmptyLeftoverBlocksNothing checks that a cgroup an earlier run left that holds no process, but can't be
// removed, blocks no epoch from being set aside, since nothing in it can have a cache mounted, and is tried again.
func TestEmptyLeftoverBlocksNothing(t *testing.T) {
	cg := newFakeCgroups()
	tc := testToolCaches(t, cg, &syncLog{})
	makeEpoch(t, tc, epochA)
	tc.choose(assignment("b", epochB))
	cg.set(func(f *fakeCgroups) {
		f.listed = []string{"leftover"}
		f.removeErr["leftover"] = syscall.EBUSY
	})
	if more := tc.pass(t.Context()); !more {
		t.Error("an empty leftover that couldn't be removed left nothing to try again")
	}
	if exists(filepath.Join(tc.root, epochA)) {
		t.Error("an empty leftover blocked setting the old epoch aside")
	}
	cg.set(func(f *fakeCgroups) { delete(f.removeErr, "leftover") })
	if more := tc.pass(t.Context()); more {
		t.Error("once the empty leftover was removed, something was still left to do")
	}
	cg.mu.Lock()
	defer cg.mu.Unlock()
	if !cg.removed["leftover"] {
		t.Error("the empty leftover was never removed")
	}
}

// TestRemoveUntilWideDirectory checks that a delete removes a directory of more entries than it reads at a time.
func TestRemoveUntilWideDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wide")
	testenv.Must(t, os.Mkdir(dir, 0o755))
	for i := range 2*removeBatch + 7 {
		testenv.Must(t, os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), nil, 0o644))
	}
	testenv.Must(t, removeUntil(t.Context(), dir))
	if exists(dir) {
		t.Error("the wide directory is still there")
	}
}

// TestRemoveUntilPassesStuckEntries checks that entries that can't be removed, a whole batch of them first, keep the
// delete from none after them, and that it reports them.
func TestRemoveUntilPassesStuckEntries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wide")
	testenv.Must(t, os.Mkdir(dir, 0o755))
	for i := range removeBatch + 10 {
		testenv.Must(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("stuck-%d", i)), nil, 0o644))
	}
	testenv.Must(t, os.WriteFile(filepath.Join(dir, "free"), nil, 0o644))
	unlinkat = func(dirfd int, name string, flags int) error {
		if strings.HasPrefix(name, "stuck-") {
			return syscall.EPERM
		}
		return unix.Unlinkat(dirfd, name, flags)
	}
	t.Cleanup(func() { unlinkat = unix.Unlinkat })
	if err := removeUntil(t.Context(), dir); !errors.Is(err, syscall.EPERM) {
		t.Errorf("removeUntil = %v; want the stuck entries' failure", err)
	}
	if exists(filepath.Join(dir, "free")) {
		t.Error("the entry after the stuck ones is still there")
	}
}

// TestRemoveUntilCrossesNoMount checks that a delete never reaches through a mount in the tree, a bind mount of the
// same filesystem included, into what it shows of elsewhere, and says so, whether openat2 refuses the crossing or is
// itself refused, as by a seccomp profile, when statx's mount IDs tell it, and that it leaves alone a directory whose
// mount neither can tell, though the tree is reached through a link.
func TestRemoveUntilCrossesNoMount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		openat2 error  // what openat2 fails with, nil to call it
		statx   error  // what statx fails with, nil to call it
		link    bool   // the tree is reached through a symbolic link
		want    string // what the delete says it left alone
	}{
		{name: "openat2", want: "mounted is a mount point"},
		{name: "ENOSYS", openat2: unix.ENOSYS, want: "mounted is a mount point"},
		{name: "EPERM", openat2: unix.EPERM, want: "mounted is a mount point"},
		{name: "EPERM through a link", openat2: unix.EPERM, link: true, want: "mounted is a mount point"},
		{name: "no mount IDs", openat2: unix.ENOSYS, statx: unix.ENOSYS, want: "tree is left alone"},
		{name: "no mount IDs through a link", openat2: unix.ENOSYS, statx: unix.ENOSYS, link: true,
			want: "tree is left alone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside := t.TempDir()
			marker := filepath.Join(outside, "marker")
			testenv.Must(t, os.WriteFile(marker, nil, 0o644))
			base, err := filepath.EvalSymlinks(t.TempDir())
			testenv.Must(t, err)
			tree := filepath.Join(base, "with space", "tree")
			mountPoint := filepath.Join(tree, "workspace", "mounted")
			testenv.Must(t, os.MkdirAll(mountPoint, 0o755))
			if err := unix.Mount(outside, mountPoint, "", unix.MS_BIND, ""); err != nil {
				testenv.Unavailable(t, "bind-mounting a directory", err)
			}
			t.Cleanup(func() { _ = unix.Unmount(mountPoint, unix.MNT_DETACH) })
			if tc.openat2 != nil {
				openat2 = func(int, string, *unix.OpenHow) (int, error) { return -1, tc.openat2 }
				t.Cleanup(func() { openat2 = unix.Openat2 })
			}
			if tc.statx != nil {
				statx = func(int, string, int, int, *unix.Statx_t) error { return tc.statx }
				t.Cleanup(func() { statx = unix.Statx })
			}
			target := tree
			if tc.link {
				target = filepath.Join(t.TempDir(), "link")
				testenv.Must(t, os.Symlink(filepath.Dir(tree), target))
				target = filepath.Join(target, "tree")
			}
			err = removeUntil(t.Context(), target)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("removeUntil = %v; want it to leave the mount point alone and say so", err)
			}
			if !exists(marker) {
				t.Error("the delete reached through the bind mount and removed what it shows")
			}
		})
	}
}

// TestRemoveUntilReportsBriefly checks that a delete that can't remove an entry deep in a tree says how many entries
// it couldn't, and the first's failure, once, rather than again at every level above it.
func TestRemoveUntilReportsBriefly(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "tree")
	deep := tree
	for range 48 {
		deep = filepath.Join(deep, "level")
	}
	testenv.Must(t, os.MkdirAll(deep, 0o755))
	stuck := filepath.Join(deep, "stuck-file")
	testenv.Must(t, os.WriteFile(stuck, nil, 0o644))
	unlinkat = func(dirfd int, name string, flags int) error {
		if strings.HasPrefix(name, "stuck-") {
			return syscall.EPERM
		}
		return unix.Unlinkat(dirfd, name, flags)
	}
	t.Cleanup(func() { unlinkat = unix.Unlinkat })
	err := removeUntil(t.Context(), tree)
	if err == nil || !strings.Contains(err.Error(), "1 entries of "+tree) || !strings.Contains(err.Error(), stuck) {
		t.Fatalf("removeUntil = %v; want one entry of the tree, naming it", err)
	}
	if len(err.Error()) > 2*len(stuck)+200 {
		t.Errorf("the report holds %d bytes for a path of %d", len(err.Error()), len(stuck))
	}
}

// TestKilledCgroupWaitedForOnce checks that a pass of the cleanup loop waits for the cgroups it killed to empty, so
// that one whose processes exit a moment after the kill is removed, and its pin released, in that pass; and that the
// wait is one for the whole pass, which its context ends, so that stuck cgroups hold up the worker's shutdown no
// longer.
func TestKilledCgroupWaitedForOnce(t *testing.T) {
	cg := newFakeCgroups()
	tc := testToolCaches(t, cg, &syncLog{})
	tc.killSettle = 5 * time.Second
	tc.track("slow", epochA)
	tc.pins[epochA]++
	cg.set(func(f *fakeCgroups) {
		f.populated["slow"] = true
		f.emptyAfter["slow"] = 3
	})
	tc.ended("slow") // waits for nothing, and hands it to the loop
	tc.mu.Lock()
	handed, held := tc.handed["slow"], tc.pins[epochA]
	tc.mu.Unlock()
	if !handed || held != 1 {
		t.Fatalf("as its attempt ended, the cgroup is handed %v, its epoch pinned %d times; want handed, pinned once",
			handed, held)
	}
	tc.pass(t.Context())
	tc.mu.Lock()
	pinned := tc.pins[epochA]
	tc.mu.Unlock()
	if pinned != 0 {
		t.Error("a cgroup that emptied a moment after its kill kept its pin past the pass")
	}
	for _, id := range []string{"stuck-1", "stuck-2", "stuck-3"} {
		tc.track(id, "")
		cg.set(func(f *fakeCgroups) { f.populated[id] = true })
		tc.ended(id)
	}
	// The three share one wait.
	tc.killSettle = 300 * time.Millisecond
	start := time.Now()
	tc.pass(t.Context())
	if took := time.Since(start); took > 2*tc.killSettle {
		t.Errorf("a pass over three stuck cgroups took %s; want one wait of %s between them", took, tc.killSettle)
	}
	// And the wait, and the pass, end with the context, starting no kill after.
	tc.killSettle = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	cg.mu.Lock()
	kills := cg.killed["stuck-1"] + cg.killed["stuck-2"] + cg.killed["stuck-3"]
	cg.mu.Unlock()
	start = time.Now()
	tc.pass(ctx)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a pass over three stuck cgroups took %s after its context ended; want it to end with it", took)
	}
	cg.mu.Lock()
	defer cg.mu.Unlock()
	if more := cg.killed["stuck-1"] + cg.killed["stuck-2"] + cg.killed["stuck-3"] - kills; more > 1 {
		t.Errorf("a pass whose context ended killed %d cgroups; want it to start none after the first", more)
	}
}
