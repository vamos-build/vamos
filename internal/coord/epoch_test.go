package coord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vamos-build/vamos/internal/api"
	"github.com/vamos-build/vamos/internal/cache"
	"github.com/vamos-build/vamos/internal/remote"
	"github.com/vamos-build/vamos/internal/sched"
	"github.com/vamos-build/vamos/internal/tracing"
)

// epochRecords wraps the fixture's stores so that a test can fail their cache epoch, and see whether the pool's lock
// was held as it was read.
type epochRecords struct {
	*cache.Memory
	err    atomic.Pointer[error]  // if set, what CacheEpoch fails with
	onRead atomic.Pointer[func()] // if set, runs as CacheEpoch reads
	pool   atomic.Pointer[pool]   // if set, whose lock CacheEpoch checks is free
	locked atomic.Bool            // a read found the pool's lock held
	reads  atomic.Int64
}

func (r *epochRecords) CacheEpoch(ctx context.Context) (uint64, string, error) {
	r.reads.Add(1)
	if f := r.onRead.Load(); f != nil {
		(*f)()
	}
	if p := r.pool.Load(); p != nil && !lockFree(p) {
		r.locked.Store(true)
	}
	if err := r.err.Load(); err != nil {
		generation, _ := r.Generation(ctx)
		if errors.Is(*err, cache.ErrNoCacheEpoch) {
			return generation, "", *err
		}
		return 0, "", *err
	}
	return r.Memory.CacheEpoch(ctx)
}

// lockFree reports whether p's lock can be taken, from another goroutine, within a few seconds: false if the caller
// holds it, as it waits for no one else for that long.
func lockFree(p *pool) bool {
	taken := make(chan struct{})
	go func() {
		p.mu.Lock()
		close(taken)
		p.mu.Unlock()
	}()
	select {
	case <-taken:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

// newEpochFixture returns a fixture over epochRecords, which warns into warned.
func newEpochFixture(t *testing.T, warned *[]error) (*fixture, *epochRecords) {
	t.Helper()
	return newEpochFixtureWithLease(t, warned, 300*time.Millisecond)
}

// newEpochFixtureWithLease returns newEpochFixture's fixture with the lease lease, for a test that registers workers
// without polling at once, which a slow run, as under the race detector, would otherwise forget.
func newEpochFixtureWithLease(t *testing.T, warned *[]error, lease time.Duration) (*fixture, *epochRecords) {
	t.Helper()
	records := &epochRecords{Memory: cache.NewMemory()}
	var mu sync.Mutex
	cfg := Config{Lease: lease, Heartbeat: lease / 6, Warn: func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if warned != nil {
			*warned = append(*warned, err)
		}
	}}
	c, err := New(records, records, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	server := httptest.NewServer((&remote.Server{Executor: c, Content: records, Workers: c.Workers()}).Handler())
	t.Cleanup(server.Close)
	return &fixture{c: c, m: records.Memory, url: server.URL}, records
}

// recordingWorker starts a worker that runs attempts as fakeRun does, and returns the assignments it was given.
func recordingWorker(t *testing.T, f *fixture) func() []remote.Assignment {
	t.Helper()
	var mu sync.Mutex
	var assignments []remote.Assignment
	startWorker(t, f, amd64, 2, fakeRun(f, func(a *remote.Assignment, _ func() bool) error {
		mu.Lock()
		defer mu.Unlock()
		assignments = append(assignments, *a)
		return nil
	}))
	return func() []remote.Assignment {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(assignments)
	}
}

// TestAssignmentsCarryCacheEpoch checks that every assignment carries the cache epoch its attempt was made in, that a
// prune gives the next attempts a new one, and that the attempt's generation is still one more than the store's count
// of prunes, as the coordinator advertises it.
func TestAssignmentsCarryCacheEpoch(t *testing.T) {
	f, records := newEpochFixture(t, nil)
	assignments := recordingWorker(t, f)
	var seen []string
	for i, nonce := range []string{"before", "after"} {
		if i > 0 {
			if _, err := records.ClearResults(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		generation, epoch, err := records.Memory.CacheEpoch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		before := len(assignments())
		if outcome, _ := runJob(t, f.c, testGraph(t, f, nonce)); outcome.Failure != nil {
			t.Fatalf("outcome = %+v", outcome.Failure)
		}
		made := assignments()[before:]
		if len(made) == 0 {
			t.Fatalf("the %s build assigned nothing", nonce)
		}
		for _, a := range made {
			if a.CacheEpoch != epoch {
				t.Errorf("the %s build's attempt %s carries the epoch %q; want %q", nonce, a.Attempt, a.CacheEpoch,
					epoch)
			}
		}
		if slices.Contains(seen, epoch) {
			t.Errorf("the %s build's epoch %s was seen before the prune", nonce, epoch)
		}
		seen = append(seen, epoch)
		if want, err := f.c.generation(t.Context()); err != nil || want != generation+1 {
			t.Errorf("the coordinator's generation is %d, %v; want %d", want, err, generation+1)
		}
	}
}

// TestAttemptGenerationConvention checks that an attempt records the generation the coordinator advertises, one more
// than the store's count of prunes, beside its cache epoch.
func TestAttemptGenerationConvention(t *testing.T) {
	f, records := newEpochFixture(t, nil)
	if _, err := records.ClearResults(t.Context()); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	reached := make(chan struct{}, 8)
	startWorker(t, f, amd64, 1, fakeRun(f, func(*remote.Assignment, func() bool) error {
		reached <- struct{}{}
		<-gate
		return nil
	}))
	done := make(chan api.Outcome, 1)
	go func() {
		outcome, _ := runJob(t, f.c, testGraph(t, f, "convention"))
		done <- outcome
	}()
	<-reached
	_, epoch, err := records.Memory.CacheEpoch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f.c.pool.mu.Lock()
	for _, at := range f.c.pool.attempts {
		if at.worker != nil && (at.generation != 2 || at.cacheEpoch != epoch) {
			t.Errorf("attempt %s is of generation %d, epoch %q; want 2, %q", at.id, at.generation, at.cacheEpoch,
				epoch)
		}
	}
	f.c.pool.mu.Unlock()
	close(gate)
	if outcome := <-done; outcome.Failure != nil {
		t.Fatalf("outcome = %+v", outcome.Failure)
	}
}

// TestPushCarriesCacheEpoch checks that a push's assignment carries the cache epoch too, so that a worker that is
// given only pushes still learns of a prune.
func TestPushCarriesCacheEpoch(t *testing.T) {
	f, records := newEpochFixture(t, nil)
	pushed := make(chan string, 1)
	startWorker(t, f, amd64, 1, func(a *remote.Assignment, _ func() bool) remote.AttemptReport {
		pushed <- a.CacheEpoch
		return remote.AttemptReport{Pushed: &api.Pushed{Image: a.Push.Result.Image}}
	})
	_, epoch, err := records.Memory.CacheEpoch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	res := api.Result{Image: strings.Repeat("a", 64)}
	if _, err := f.c.Submit(t.Context(), api.Request{Push: &api.PushRequest{Result: res,
		Destination: "example.com/app:v1"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-pushed:
		if got != epoch {
			t.Errorf("the push carries the epoch %q; want %q", got, epoch)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the push never reached the worker")
	}
}

// TestAssignmentWithoutCacheEpoch checks that an epoch the store can't find or make leaves assignments without one,
// reported once for the generation, while the build succeeds; and that an unreadable generation fails the attempt,
// as it fences the attempt's result.
func TestAssignmentWithoutCacheEpoch(t *testing.T) {
	var warned []error
	f, records := newEpochFixture(t, &warned)
	assignments := recordingWorker(t, f)
	noEpoch := error(&wrappedNoEpoch{})
	records.err.Store(&noEpoch)
	if outcome, _ := runJob(t, f.c, testGraph(t, f, "no epoch")); outcome.Failure != nil {
		t.Fatalf("without an epoch, outcome = %+v; want success", outcome.Failure)
	}
	for _, a := range assignments() {
		if a.CacheEpoch != "" {
			t.Errorf("attempt %s carries the epoch %q; want none", a.Attempt, a.CacheEpoch)
		}
	}
	if len(warned) != 1 || !errors.Is(warned[0], cache.ErrNoCacheEpoch) {
		t.Errorf("warned %v; want the missing epoch once", warned)
	}
	unreadable := errors.New("disk on fire")
	records.err.Store(&unreadable)
	outcome, _ := runJob(t, f.c, testGraph(t, f, "unreadable"))
	if outcome.Failure == nil || !strings.Contains(outcome.Failure.Message, "reading the build cache's generation") {
		t.Errorf("with an unreadable generation, outcome = %+v; want the generation's failure", outcome.Failure)
	}
}

// TestStaleAttemptSentWithoutCacheEpoch checks that an attempt queued before a prune, and sent after the pool has read
// the generation the prune made, goes without its epoch, so that a worker that registered with the newer epoch never
// takes the older one back as current, while an attempt of the newer generation keeps its own, and that the stale
// attempt's report is still refused.
func TestStaleAttemptSentWithoutCacheEpoch(t *testing.T) {
	f, records := newEpochFixtureWithLease(t, nil, 5*time.Second)
	p := f.c.pool
	queue := func(id string) {
		t.Helper()
		_, epoch, err := p.readCacheEpoch(t.Context())
		if err != nil || epoch == "" {
			t.Fatalf("readCacheEpoch = %q, %v", epoch, err)
		}
		at := injectAttempt(t, f, id, &sched.Request{Action: &sched.Action{Kind: sched.KindTask}})
		p.mu.Lock()
		at.cacheEpoch = epoch
		p.mu.Unlock()
	}
	queue("stale")
	if _, err := records.ClearResults(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The worker registers after the prune, so that it holds the newer epoch before it is sent the stale attempt.
	client, reg := registerClient(t, f)
	queue("current")
	_, current, err := p.readCacheEpoch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if reg.CacheEpoch != current {
		t.Fatalf("the registration carries the epoch %q; want the newer %q", reg.CacheEpoch, current)
	}
	for _, want := range []struct{ id, epoch string }{{"stale", ""}, {"current", current}} {
		a, err := client.NextAssignment(t.Context(), reg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if a.Attempt != want.id || a.CacheEpoch != want.epoch {
			t.Errorf("assigned %s with the epoch %q; want %s with %q", a.Attempt, a.CacheEpoch, want.id, want.epoch)
		}
		// Frees the worker's one slot for the next.
		err = client.Report(t.Context(), a.Attempt, remote.AttemptReport{})
		if a.Attempt == "stale" && !errors.Is(err, remote.ErrStaleAttempt) {
			t.Errorf("the stale attempt's report gave %v; want it refused as stale", err)
		}
	}
}

// wrappedNoEpoch is an error that wraps cache.ErrNoCacheEpoch, as a damaged epoch directory gives.
type wrappedNoEpoch struct{}

func (*wrappedNoEpoch) Error() string { return "no cache epoch: the directory is damaged" }
func (*wrappedNoEpoch) Unwrap() error { return cache.ErrNoCacheEpoch }

// TestRegistrationCarriesCacheEpoch checks that a registration carries the current cache epoch, read without the
// pool's lock held, and still succeeds without one when it can't be read.
func TestRegistrationCarriesCacheEpoch(t *testing.T) {
	f, records := newEpochFixture(t, nil)
	records.pool.Store(f.c.pool)
	_, epoch, err := records.Memory.CacheEpoch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	register := func() remote.Registration {
		t.Helper()
		client, err := remote.NewWorkerClient(f.url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		reg, err := client.Register(t.Context(), remote.WorkerInfo{Platform: amd64, Isolation: "chroot",
			Version: "test", ActionVersion: sched.ActionVersion, Capacity: 1})
		if err != nil {
			t.Fatal(err)
		}
		return reg
	}
	reads := records.reads.Load()
	if reg := register(); reg.CacheEpoch != epoch {
		t.Errorf("the registration carries the epoch %q; want %q", reg.CacheEpoch, epoch)
	}
	if records.reads.Load() == reads || records.locked.Load() {
		t.Errorf("the epoch was read %d times, with the pool's lock held %v; want read without it",
			records.reads.Load()-reads, records.locked.Load())
	}
	unreadable := errors.New("disk on fire")
	records.err.Store(&unreadable)
	if reg := register(); reg.CacheEpoch != "" || reg.ID == "" {
		t.Errorf("with an unreadable epoch, the registration is %+v; want one without an epoch", reg)
	}
	// A registration that ends while the epoch is read adds no worker.
	records.err.Store(nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	onRead := func() { cancel() }
	records.onRead.Store(&onRead)
	f.c.pool.mu.Lock()
	before := len(f.c.pool.workers)
	f.c.pool.mu.Unlock()
	if _, err := f.c.pool.Register(ctx, remote.WorkerInfo{Platform: amd64, ActionVersion: sched.ActionVersion,
		Capacity: 1}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled registration = %v; want %v", err, context.Canceled)
	}
	f.c.pool.mu.Lock()
	defer f.c.pool.mu.Unlock()
	if len(f.c.pool.workers) != before {
		t.Errorf("a cancelled registration added a worker")
	}
}

// paddedAssignment returns an assignment whose encoding, with its trailing newline, is exactly size bytes, without
// the cache environments and epoch that extra gives it, by padding its request's workspace name.
func paddedAssignment(t *testing.T, size int, extra func(*remote.Assignment)) remote.Assignment {
	t.Helper()
	a := remote.Assignment{Attempt: "a", Request: &sched.Request{Action: &sched.Action{Kind: sched.KindTask}},
		Lease: time.Second}
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	a.Request.Workspace = strings.Repeat("w", size-len(data)-len(`,"workspace":""`)-1)
	if extra != nil {
		extra(&a)
	}
	return a
}

// assignmentSize returns the length of a's encoding with its trailing newline, as a worker reads it.
func assignmentSize(t *testing.T, a remote.Assignment) int {
	t.Helper()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(a); err != nil {
		t.Fatal(err)
	}
	return buf.Len()
}

// TestEncodeAssignmentFallbacks checks that an assignment that its cache environments would push over the limit is
// sent without them but with its epoch, that one that its epoch alone pushes over, starting from one exactly at the
// limit, is sent as it would be without the epoch, that the fallbacks never change the request the scheduler shares,
// and that one too large without both is refused.
func TestEncodeAssignmentFallbacks(t *testing.T) {
	epoch := strings.Repeat("e", 32)
	envs := map[string]string{"//:tool": strings.Repeat("0", 64)}
	exact := paddedAssignment(t, remote.MaxJSONBody, nil)
	if got := assignmentSize(t, exact); got != remote.MaxJSONBody {
		t.Fatalf("the padded assignment encodes to %d bytes; want %d", got, remote.MaxJSONBody)
	}
	for _, tc := range []struct {
		name        string
		size        int
		envs, epoch bool
		wantEnvs    bool
		wantEpoch   bool
		wantErr     bool
	}{
		{name: "fits with both", size: 1 << 10, envs: true, epoch: true, wantEnvs: true, wantEpoch: true},
		{name: "the environments push it over", size: remote.MaxJSONBody - 100, envs: true, epoch: true,
			wantEpoch: true},
		{name: "the epoch alone pushes it over", size: remote.MaxJSONBody, epoch: true},
		{name: "both push it over", size: remote.MaxJSONBody, envs: true, epoch: true},
		{name: "one byte over without both", size: remote.MaxJSONBody + 1, envs: true, epoch: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := paddedAssignment(t, tc.size, func(a *remote.Assignment) {
				if tc.envs {
					a.Request.CacheEnvironments = maps.Clone(envs)
				}
				if tc.epoch {
					a.CacheEpoch = epoch
				}
			})
			shared := a.Request
			body, err := encodeAssignment(a)
			if !maps.Equal(shared.CacheEnvironments, a.Request.CacheEnvironments) || (tc.envs &&
				!maps.Equal(shared.CacheEnvironments, envs)) {
				t.Errorf("the shared request now names %v; want it unchanged", shared.CacheEnvironments)
			}
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "more than the") {
					t.Errorf("encodeAssignment = %v; want it refused as too large", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(body) > remote.MaxJSONBody || body[len(body)-1] != '\n' {
				t.Errorf("the body holds %d bytes, ending %q; want at most %d, ending with a newline", len(body),
					body[len(body)-1], remote.MaxJSONBody)
			}
			var got remote.Assignment
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if (got.Request.CacheEnvironments != nil) != tc.wantEnvs || (got.CacheEpoch != "") != tc.wantEpoch {
				t.Errorf("the body carries environments %v and epoch %q; want environments %v, epoch %v",
					got.Request.CacheEnvironments, got.CacheEpoch, tc.wantEnvs, tc.wantEpoch)
			}
			if !tc.wantEnvs && !tc.wantEpoch {
				// Sent as an assignment from before cache epochs would be.
				plain := a
				req := *a.Request
				req.CacheEnvironments = nil
				plain.Request, plain.CacheEpoch = &req, ""
				want, err := json.Marshal(plain)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(body, append(want, '\n')) {
					t.Error("the body differs from the assignment's without environments and epoch")
				}
			}
		})
	}
}

// injectAttempt queues an attempt of req, outside any build, on f's pool, as a build's would be, in the newest
// generation the pool has read, and returns it.
func injectAttempt(t *testing.T, f *fixture, id string, req *sched.Request) *attempt {
	t.Helper()
	req.RunPlatform = "linux/amd64"
	at := &attempt{id: id, req: req, trace: t.Context(), done: make(chan struct{})}
	p := f.c.pool
	p.mu.Lock()
	at.generation = p.newestGeneration
	p.attempts[at.id] = at
	p.pending = append(p.pending, at)
	p.wake()
	p.mu.Unlock()
	return at
}

// registerClient registers a worker of capacity one through a client of the test's own, so that the test polls for it.
func registerClient(t *testing.T, f *fixture) (*remote.WorkerClient, remote.Registration) {
	t.Helper()
	client, err := remote.NewWorkerClient(f.url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	reg, err := client.Register(t.Context(), remote.WorkerInfo{Platform: amd64, Isolation: "chroot", Version: "test",
		ActionVersion: sched.ActionVersion, Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	return client, reg
}

// TestAssignmentTooLargeFails checks that an assignment too large for any worker to read, even without its cache
// metadata, fails its attempt with an error that says so, rather than going to each worker in turn, while the worker
// that polled runs the next attempt once and keeps polling under the same registration.
func TestAssignmentTooLargeFails(t *testing.T) {
	f, _ := newEpochFixtureWithLease(t, nil, 5*time.Second)
	client, reg := registerClient(t, f)
	huge := injectAttempt(t, f, "huge", &sched.Request{Action: &sched.Action{Kind: sched.KindTask},
		Workspace: strings.Repeat("w", remote.MaxJSONBody)})
	small := injectAttempt(t, f, "small", &sched.Request{Action: &sched.Action{Kind: sched.KindTask}})
	a, err := client.NextAssignment(t.Context(), reg.ID)
	if err != nil || a == nil || a.Attempt != small.id {
		t.Fatalf("NextAssignment = %+v, %v; want the small attempt", a, err)
	}
	select {
	case <-huge.done:
		if huge.err == nil || !strings.Contains(huge.err.Error(), "more than the") {
			t.Errorf("the huge attempt ended with %v; want it refused as too large", huge.err)
		}
	default:
		t.Error("the huge attempt hasn't ended")
	}
	// The worker polls again under the same registration, with only the small attempt's slot taken, and is given
	// nothing more.
	f.c.pool.mu.Lock()
	if w := f.c.pool.workers[reg.ID]; w == nil || w.running != 1 {
		t.Errorf("the worker is %+v; want it registered with the small attempt alone running", w)
	}
	f.c.pool.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if a, err := client.NextAssignment(ctx, reg.ID); a != nil || (err != nil && ctx.Err() == nil) {
		t.Errorf("polling again = %+v, %v; want nothing", a, err)
	}
}

// hugeRequest returns a request too large for any worker to read, whatever its assignment drops.
func hugeRequest() *sched.Request {
	return &sched.Request{Action: &sched.Action{Kind: sched.KindTask},
		Workspace: strings.Repeat("w", remote.MaxJSONBody)}
}

// TestAssignmentCancelledPoll checks that a poll that ends while an assignment is encoded takes no work: one too large
// to send still fails, and one that fits goes back to the head of the queue with the worker's slot free, so that a
// worker still polling takes it, rather than its lease running out on a worker never given it.
func TestAssignmentCancelledPoll(t *testing.T) {
	for _, tc := range []struct {
		name  string
		huge  bool
		first string // the attempt whose encode the poll ends during
	}{
		{name: "too large", huge: true, first: "huge"},
		{name: "fits", first: "small"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newEpochFixtureWithLease(t, nil, 5*time.Second)
			_, reg := registerClient(t, f)
			p := f.c.pool
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p.encoded = func(_ context.Context, at *attempt) {
				if at.id == tc.first {
					cancel()
				}
			}
			var huge *attempt
			if tc.huge {
				huge = injectAttempt(t, f, "huge", hugeRequest())
			}
			small := injectAttempt(t, f, "small", &sched.Request{Action: &sched.Action{Kind: sched.KindTask}})
			if body, err := p.NextAssignment(ctx, reg.ID); body != nil || !errors.Is(err, context.Canceled) {
				t.Errorf("the cancelled poll = %q, %v; want nothing and %v", body, err, context.Canceled)
			}
			if huge != nil {
				select {
				case <-huge.done:
					if huge.err == nil || !strings.Contains(huge.err.Error(), "more than the") {
						t.Errorf("the huge attempt ended with %v; want it refused as too large", huge.err)
					}
				default:
					t.Error("the huge attempt hasn't ended")
				}
			}
			p.mu.Lock()
			if small.worker != nil || len(p.pending) == 0 || p.pending[0] != small || small.ended() {
				t.Error("the small attempt isn't first in the queue, waiting for a worker")
			}
			if w := p.workers[reg.ID]; w == nil || w.running != 0 {
				t.Errorf("the worker is %+v; want it with no attempt running", w)
			}
			p.mu.Unlock()
			// The worker polls again and takes it.
			p.encoded = nil
			again, cancelAgain := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancelAgain()
			body, err := p.NextAssignment(again, reg.ID)
			if a := decodeAssignment(t, body); err != nil || a == nil || a.Attempt != small.id {
				t.Errorf("polling again = %+v, %v; want the small attempt", a, err)
			}
		})
	}
}

// TestAssignmentKilledAndPollCancelled checks that an attempt whose build is cancelled, and whose worker's poll ends,
// while its assignment is encoded ends then, rather than wait in the queue for good, so that a prune can run.
func TestAssignmentKilledAndPollCancelled(t *testing.T) {
	f, _ := newEpochFixtureWithLease(t, nil, 5*time.Second)
	_, reg := registerClient(t, f)
	p := f.c.pool
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := testGraph(t, f, "killed and cancelled")
	id, err := f.c.Submit(t.Context(), api.Request{Graph: &req})
	if err != nil {
		t.Fatal(err)
	}
	var held *attempt
	p.encoded = func(_ context.Context, at *attempt) {
		held = at
		if err := f.c.Cancel(context.Background(), id); err != nil {
			t.Error(err)
		}
		waitFor(t, func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			return at.killed
		})
		cancel()
	}
	if body, err := p.NextAssignment(ctx, reg.ID); body != nil || err == nil {
		t.Errorf("NextAssignment = %q, %v; want nothing", body, err)
	}
	if held == nil || !held.ended() {
		t.Fatal("the killed attempt hasn't ended")
	}
	waitFor(t, func() bool { return p.liveAttempts() == 0 })
}

// TestAssignmentReleasedDuringEncode checks that an attempt whose last build leaves while its assignment is encoded is
// not sent, but waits again, unsent, and is taken back as work no build wants, so that no worker runs it and a prune
// can run, though it is too large to send, which then fails nothing.
func TestAssignmentReleasedDuringEncode(t *testing.T) {
	for _, tc := range []struct {
		name      string
		workspace string
	}{
		{
			name: "fits",
		},
		{
			name:      "too large",
			workspace: strings.Repeat("w", remote.MaxJSONBody),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newEpochFixtureWithLease(t, nil, 5*time.Second)
			// A first build resolves the pull, so that the attempt held is a task's, which carries the workspace.
			warm := startWorker(t, f, amd64, 1, fakeRun(f, nil))
			if outcome, _ := runJob(t, f.c, testGraph(t, f, "warm "+tc.name)); outcome.Failure != nil {
				t.Fatalf("outcome = %+v", outcome.Failure)
			}
			warm.stop()
			<-warm.done
			waitFor(t, func() bool { // its poll has ended on the server too
				f.c.pool.mu.Lock()
				defer f.c.pool.mu.Unlock()
				w := f.c.pool.workers[warm.reg.ID]
				return w == nil || w.polling == 0
			})
			_, reg := registerClient(t, f)
			p := f.c.pool
			req := testGraph(t, f, "released "+tc.name)
			req.Workspace = tc.workspace
			id, err := f.c.Submit(t.Context(), api.Request{Graph: &req})
			if err != nil {
				t.Fatal(err)
			}
			var held *attempt
			p.encoded = func(_ context.Context, at *attempt) {
				if held != nil {
					return
				}
				held = at
				if err := f.c.Release(context.Background(), id); err != nil {
					t.Error(err)
				}
				waitFor(t, func() bool { return !sched.Demanded(at.queued) })
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if body, err := p.NextAssignment(ctx, reg.ID); body != nil {
				t.Errorf("NextAssignment = %s, %v; want nothing sent", decodeAssignment(t, body).Attempt, err)
			}
			if held == nil {
				t.Fatal("no assignment was encoded")
			}
			if held.req == nil || held.req.Action.Kind == sched.KindResolve || held.req.Workspace != tc.workspace {
				t.Fatalf("the attempt held is %+v; want a task's of the build", held.req)
			}
			if _, err := encodeAssignment(remote.Assignment{Request: held.req}); (err != nil) != (tc.workspace != "") {
				t.Errorf("encoding the held assignment = %v; want it too large just when the workspace is", err)
			}
			waitFor(t, held.ended)
			if !errors.Is(held.err, context.Canceled) {
				t.Errorf("the released attempt ended with %v; want it taken back", held.err)
			}
			waitFor(t, func() bool { return p.liveAttempts() == 0 })
		})
	}
}

// TestCancelledPushNotSent checks that a push cancelled while its assignment is encoded is not sent, though the
// job's wait has yet to mark it killed, since a push is never retried and its worker would make its write.
func TestCancelledPushNotSent(t *testing.T) {
	cfg, reader := metered(t, Config{Lease: 5 * time.Second, Heartbeat: 100 * time.Millisecond})
	f := newFixture(t, cfg)
	_, reg := registerClient(t, f)
	p := f.c.pool
	res := api.Result{Image: strings.Repeat("a", 64)}
	id, err := f.c.Submit(t.Context(), api.Request{Push: &api.PushRequest{Result: res,
		Destination: "example.com/app:v1"}})
	if err != nil {
		t.Fatal(err)
	}
	var held *attempt
	p.encoded = func(_ context.Context, at *attempt) {
		held = at
		if err := f.c.Cancel(context.Background(), id); err != nil {
			t.Error(err)
		}
		waitFor(t, func() bool { return at.queued.Err() != nil })
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if body, _ := p.NextAssignment(ctx, reg.ID); body != nil {
		t.Errorf("the cancelled push %s was sent", decodeAssignment(t, body).Attempt)
	}
	if held == nil || !held.ended() {
		t.Fatal("the cancelled push hasn't ended")
	}
	if err := f.c.Watch(t.Context(), id, 0, func(api.Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// Taken back once, whichever of the handoff and the job's wait saw the cancellation first.
	checkMeasured(t, reader, 1, "vamos.attempts.killed", reason(killWithdrawn))
	if got := held.tryOutcome(nil, held.err); got != "undelivered" {
		t.Errorf("the cancelled push's try ended %q; want undelivered", got)
	}
}

// TestCancelledDuringEncodeCounted checks that an attempt ended unsent because its context ended while its
// assignment was encoded, before the job's wait has seen it, is counted as taken back, by the handoff.
func TestCancelledDuringEncodeCounted(t *testing.T) {
	cfg, reader := metered(t, Config{Lease: 5 * time.Second, Heartbeat: 100 * time.Millisecond})
	f := newFixture(t, cfg)
	_, reg := registerClient(t, f)
	p := f.c.pool
	at := injectAttempt(t, f, "a", &sched.Request{Action: &sched.Action{Kind: sched.KindTask}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := p.now
	t.Cleanup(func() {
		p.mu.Lock()
		p.now = now
		p.mu.Unlock()
	})
	// The attempt's context ends as the handoff would see it, with no wait of a job's to see it first, and the
	// worker's poll ends, so that nothing but the handoff sees the worker before the sweep.
	p.encoded = func(_ context.Context, held *attempt) {
		ended, cancelAttempt := context.WithCancel(context.Background())
		cancelAttempt()
		held.queued = ended
		cancel()
		// The encode outlasts a lease.
		later := time.Now().Add(2 * p.cfg.Lease)
		p.mu.Lock()
		p.now = func() time.Time { return later }
		p.mu.Unlock()
	}
	if body, err := p.NextAssignment(ctx, reg.ID); body != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("NextAssignment = %q, %v; want nothing and %v", body, err, context.Canceled)
	}
	if !at.ended() || !at.undelivered {
		t.Fatal("the cancelled attempt hasn't ended undelivered")
	}
	checkMeasured(t, reader, 1, "vamos.attempts.killed", reason(killWithdrawn))
	// The worker is still registered after a sweep, its poll seen as the encode ended.
	p.expire()
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.workers[reg.ID]; !ok {
		t.Error("the worker was forgotten")
	}
}

// TestUnsentTryOutcome checks that the try of an attempt too large to send ends as undelivered, which the try's
// metrics leave out, rather than as a try that ran and failed.
func TestUnsentTryOutcome(t *testing.T) {
	f, _ := newEpochFixtureWithLease(t, nil, 5*time.Second)
	_, reg := registerClient(t, f)
	huge := injectAttempt(t, f, "huge", hugeRequest())
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, _ = f.c.pool.NextAssignment(ctx, reg.ID)
	<-huge.done
	if got := huge.tryOutcome(nil, huge.err); got != "undelivered" {
		t.Errorf("the try's outcome is %q; want undelivered", got)
	}
	// One that the pool's closing, or a kill, ends while it is encoded ran on no worker either.
	closing := &attempt{delivering: true, killed: true}
	if got := closing.tryOutcome(nil, errPoolClosed); got != "undelivered" {
		t.Errorf("an attempt ended while encoded has the outcome %q; want undelivered", got)
	}
}

// TestAssignmentTooLargeOutlastsItsLease checks that an attempt too large to send fails for that, rather than as
// lost to its worker and tried again, though its lease passes, and a sweep runs, while it is encoded.
func TestAssignmentTooLargeOutlastsItsLease(t *testing.T) {
	f, _ := newEpochFixtureWithLease(t, nil, 5*time.Second)
	_, reg := registerClient(t, f)
	p := f.c.pool
	p.encoded = func(_ context.Context, at *attempt) {
		later := time.Now().Add(2 * p.cfg.Lease)
		p.mu.Lock()
		p.now = func() time.Time { return later }
		p.mu.Unlock()
		p.expire()
	}
	huge := injectAttempt(t, f, "huge", hugeRequest())
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, _ = p.NextAssignment(ctx, reg.ID)
	<-huge.done
	if huge.lost || huge.err == nil || !strings.Contains(huge.err.Error(), "more than the") {
		t.Errorf("the huge attempt ended lost %v with %v; want it refused as too large", huge.lost, huge.err)
	}
}

// TestAssignmentAtTheLimitThroughThePool checks that the pool sends an assignment of exactly remote.MaxJSONBody bytes,
// its trailing newline included, that a worker's HTTP client reads whole, sends one that its cache epoch alone would
// push over the limit without the epoch, and fails one a byte over without either.
func TestAssignmentAtTheLimitThroughThePool(t *testing.T) {
	epoch := strings.Repeat("e", 32)
	for _, tc := range []struct {
		name      string
		size      int
		epoch     string
		wantErr   bool
		wantEpoch string
	}{
		{name: "exactly the limit", size: remote.MaxJSONBody},
		{name: "the epoch pushes it over", size: remote.MaxJSONBody, epoch: epoch},
		{name: "fits with the epoch", size: remote.MaxJSONBody - 100, epoch: epoch, wantEpoch: epoch},
		{name: "one byte over", size: remote.MaxJSONBody + 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newEpochFixtureWithLease(t, nil, 5*time.Second)
			client, reg := registerClient(t, f)
			// The assignment the pool makes of an attempt outside any build, padded to size without its epoch.
			a := remote.Assignment{Attempt: "a", Request: &sched.Request{Action: &sched.Action{Kind: sched.KindTask},
				RunPlatform: "linux/amd64"}, Lease: f.c.cfg.Lease, Trace: &tracing.CallContext{}}
			a.Request.Workspace = strings.Repeat("w", tc.size-assignmentSize(t, a)-len(`,"workspace":""`))
			if got := assignmentSize(t, a); got != tc.size {
				t.Fatalf("the padded assignment encodes to %d bytes; want %d", got, tc.size)
			}
			at := injectAttempt(t, f, a.Attempt, a.Request)
			at.cacheEpoch = tc.epoch
			if tc.wantErr {
				// The worker is given what is queued behind it instead.
				injectAttempt(t, f, "small", &sched.Request{Action: &sched.Action{Kind: sched.KindTask}})
			}
			got, err := client.NextAssignment(t.Context(), reg.ID)
			if tc.wantErr {
				<-at.done
				if at.err == nil || !strings.Contains(at.err.Error(), "more than the") {
					t.Errorf("the attempt ended with %v; want it refused as too large", at.err)
				}
				if err != nil || got == nil || got.Attempt != "small" {
					t.Errorf("NextAssignment = %+v, %v; want the small attempt", got, err)
				}
				return
			}
			if err != nil || got == nil {
				t.Fatalf("NextAssignment = %+v, %v; want the whole assignment", got, err)
			}
			if got.Request.Workspace != a.Request.Workspace || got.CacheEpoch != tc.wantEpoch {
				t.Errorf("the assignment holds a workspace of %d bytes, epoch %q; want %d bytes, epoch %q",
					len(got.Request.Workspace), got.CacheEpoch, len(a.Request.Workspace), tc.wantEpoch)
			}
		})
	}
}

// TestAssignmentEncodedOutsideTheLock checks that an assignment is encoded with the pool's lock free, and that an
// encode held past a short lease, a poll cancelled during it, or a build cancelled during it, each leave the worker's
// slots free and the work delivered or ended as the lease and the build say.
func TestAssignmentEncodedOutsideTheLock(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelPoll  bool
		cancelBuild bool
		wantFailure bool
	}{
		{name: "held past the lease"},
		{name: "a poll cancelled", cancelPoll: true},
		{name: "a build cancelled", cancelBuild: true, wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newEpochFixture(t, nil)
			p := f.c.pool
			held := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			var locked atomic.Bool
			var heldID string
			var heldAt *attempt
			p.encoded = func(_ context.Context, at *attempt) {
				if !lockFree(p) {
					locked.Store(true)
				}
				once.Do(func() {
					heldID, heldAt = at.id, at
					close(held)
					<-release
				})
			}
			// The first poller is a client of the test's own, so that its poll can be cancelled.
			client, err := remote.NewWorkerClient(f.url)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { client.Close() })
			reg, err := client.Register(t.Context(), remote.WorkerInfo{Platform: amd64, Isolation: "chroot",
				Version: "test", ActionVersion: sched.ActionVersion, Capacity: 1})
			if err != nil {
				t.Fatal(err)
			}
			pollCtx, cancelPoll := context.WithCancel(t.Context())
			defer cancelPoll()
			polled := make(chan *remote.Assignment, 1)
			go func() {
				a, _ := client.NextAssignment(pollCtx, reg.ID)
				polled <- a
			}()
			req := testGraph(t, f, "held "+tc.name)
			id, err := f.c.Submit(t.Context(), api.Request{Graph: &req})
			if err != nil {
				t.Fatal(err)
			}
			<-held
			switch {
			case tc.cancelPoll:
				cancelPoll()
			case tc.cancelBuild:
				if err := f.c.Cancel(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				waitFor(t, func() bool {
					p.mu.Lock()
					defer p.mu.Unlock()
					return heldAt.killed
				})
			default:
				time.Sleep(2 * f.c.cfg.Lease)
			}
			close(release)
			if tc.cancelBuild {
				// Its attempt ends unsent, and the poll waits on for other work, until it ends.
				waitFor(t, heldAt.ended)
				cancelPoll()
			}
			// A poll that ended, or an attempt whose build was cancelled, is never sent; one whose lease passed while
			// it was encoded is, with its lease started again.
			var first *remote.Assignment
			select {
			case first = <-polled:
			case <-time.After(10 * time.Second):
				t.Fatal("the first poll never returned")
			}
			switch {
			case tc.cancelPoll && first != nil:
				t.Errorf("the cancelled poll was given %s", first.Attempt)
			case tc.cancelBuild && first != nil:
				t.Errorf("the first poll was given %s of a cancelled build", first.Attempt)
			case !tc.cancelPoll && !tc.cancelBuild && (first == nil || first.Attempt != heldID):
				t.Errorf("the first poll was given %+v; want the attempt %s whose encode outlasted its lease", first,
					heldID)
			}
			// What the first poller was given it never runs: a worker of the fixture's runs what is retried.
			startWorker(t, f, amd64, 1, fakeRun(f, nil))
			if err := f.c.Watch(t.Context(), id, 0, func(api.Event) error { return nil }); err != nil {
				t.Fatal(err)
			}
			outcome, err := f.c.Result(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if (outcome.Failure != nil) != tc.wantFailure {
				t.Errorf("outcome = %+v; want failure %v", outcome.Failure, tc.wantFailure)
			}
			if locked.Load() {
				t.Error("an assignment was encoded with the pool's lock held")
			}
			waitFor(t, func() bool {
				p.mu.Lock()
				defer p.mu.Unlock()
				w := p.workers[reg.ID]
				return w == nil || w.running == 0
			})
		})
	}
}

// TestAssignmentBodyLimitOverHTTP checks that a worker's HTTP client reads an assignment body of exactly
// remote.MaxJSONBody bytes, its trailing newline included, as the server sends the pool's body, and refuses one a byte
// longer, so that the pool's limit is the worker's.
func TestAssignmentBodyLimitOverHTTP(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int
		wantErr bool
	}{
		{name: "exactly the limit", size: remote.MaxJSONBody},
		{name: "one byte over", size: remote.MaxJSONBody + 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := paddedAssignment(t, tc.size, nil)
			data, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			body := append(data, '\n')
			if len(body) != tc.size {
				t.Fatalf("the body holds %d bytes; want %d", len(body), tc.size)
			}
			server := httptest.NewServer((&remote.Server{Workers: &bodyWorkers{body: body}}).Handler())
			t.Cleanup(server.Close)
			client, err := remote.NewWorkerClient(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { client.Close() })
			got, err := client.NextAssignment(t.Context(), "w")
			if tc.wantErr {
				if err == nil {
					t.Error("NextAssignment read a body over the limit")
				}
				return
			}
			if err != nil || got == nil || got.Request.Workspace != a.Request.Workspace {
				t.Errorf("NextAssignment = %v; want the assignment of exactly the limit", err)
			}
		})
	}
}

// bodyWorkers answers every poll with body, as the pool would with an assignment it encoded.
type bodyWorkers struct {
	remote.Workers
	body []byte
}

func (w *bodyWorkers) NextAssignment(context.Context, string) ([]byte, error) {
	return w.body, nil
}
