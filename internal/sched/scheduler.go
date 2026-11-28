package sched

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vamos-build/vamos/internal/api"
	"github.com/vamos-build/vamos/internal/cache"
	"github.com/vamos-build/vamos/internal/graph"
	"github.com/vamos-build/vamos/internal/tracing"

	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/docker/reference"
)

// Request is one self-contained action, as the Scheduler hands it to a Runner:
// the keyed payload, which the action's key digests, and execution metadata, which the key excludes.
// A worker needs nothing else to execute it, and never the graph or the record store; it crosses as JSON.
type Request struct {
	Action *Action       `json:"action"`        // the keyed payload
	Key    digest.Digest `json:"key,omitempty"` // the payload's key, under which a layer's or task's result is kept

	// Epoch is what a layer or task stamps its files with: resolved by the Scheduler from its base,
	// the tasks whose files it adds and the requested timestamp.
	Epoch time.Time `json:"epoch,omitzero"`
	// Platform is the platform of the image a layer or task is built on, which buildah is told to expect;
	// "" on scratch.
	Platform string `json:"platform,omitempty"`
	// RunPlatform is the platform of the executor that runs the action: its image's, ImagePlatform, where the
	// executor runs that natively, as Options.Native says, and otherwise the graph's execution platform;
	// a coordinator gives an action that runs commands only to a worker of it, and one that runs none, a resolve or
	// a target that only adds files, to a worker of it if one is registered and otherwise to any.
	RunPlatform string `json:"run_platform,omitempty"`
	// Bases is where the base image's bytes are, for a Runner whose store lacks it; the image is Action.Base.
	Bases []cache.Location `json:"bases,omitempty"`
	// Displays names each step as the BUILD file wrote it, by index, for the trace; messages are the Scheduler's.
	Displays []string `json:"displays,omitempty"`
	// Tag is the record of the tag a resolve resolves, or of its pin if Action.Pinned, as the record store has it,
	// or nil if it has none, so that the Runner reads no record.
	Tag *cache.TagRecord `json:"tag,omitempty"`
	// Force says the job asked for this run, as --rebuild of a layer or task does, or a regeneration:
	// it never joins an attempt in flight, and consulted no cache.
	Force bool `json:"force,omitempty"`
	// Rewrite names the blobs found corrupt in this job, which a task that makes them writes again
	// rather than finding them present.
	Rewrite map[digest.Digest]bool `json:"rewrite,omitempty"`
	// Emulated says the action's run() steps run in an image for another platform than RunPlatform,
	// so under emulation: such work goes only to a worker that emulates ImagePlatform.
	Emulated bool `json:"emulated,omitempty"`
	// Permitted says the job permits emulated execution; a job without it may attach to an emulating attempt in
	// flight, but starts none, and fails the target with the mismatch message instead.
	Permitted bool `json:"permitted,omitempty"`
	// Secrets are the values of the secrets that the action's run() steps are given, by ID.
	// They are never encoded, so that no wire, record or trace carries them: only a Runner in the process that the
	// job runs in, as the local executor's does, has them, and any other fails the step that needs one.
	Secrets map[string][]byte `json:"-"`
	// Workspace is the name of the workspace whose job started the attempt, as Options.Workspace gives it, which
	// chooses the workspace's tool caches where the Runner keeps them; it is no part of the key, so that a result, or
	// an attempt in flight, is shared by jobs of every workspace.
	Workspace string `json:"workspace,omitempty"`
	// NoToolCaches asks the Runner to give the attempt empty tool caches of its own, as Options.NoToolCaches says.
	NoToolCaches bool `json:"no_tool_caches,omitempty"`
	// CacheEnvironments names, by the label of each tool cache the action mounts, the environment the Runner keeps
	// the workspace's cache apart for: the image ID, as hex, of the node the mount names, or of the action's base,
	// or on Scratch, "scratch/" and the platform the steps run for, normalized, a layer's image platform or a task's
	// run platform. Like Workspace, it is no part of the key, so a job that joins an attempt, or reuses its result,
	// gets the caches that the attempt's own job chose. It is encoded, so that it reaches a worker that keeps
	// caches as it does a Runner in the job's process.
	CacheEnvironments map[string]string `json:"cache_environments,omitempty"`
}

// ImagePlatform returns the platform of the image the action's run() steps run in: Platform, or for an action on
// Scratch, whose base has no platform, the platform of the image it makes.
func (r *Request) ImagePlatform() string {
	if r.Action != nil && r.Action.Base == Scratch {
		return r.Action.Platform
	}
	return r.Platform
}

// RunsCommands reports whether the action has a run() step, which must run on RunPlatform; a resolve has none.
func (r *Request) RunsCommands() bool {
	if r.Action == nil {
		return false
	}
	for _, in := range r.Action.Steps {
		if in.Op == graph.OpRun {
			return true
		}
	}
	return false
}

// Report is what a Runner returns from an attempt, for the caller to record once the artifact is published:
// the result, and for a resolve the tag record to write, with its instance for the platform complete.
// It crosses as JSON, from a worker to its coordinator.
type Report struct {
	Result    *cache.ActionResult `json:"result"`
	Tag       string              `json:"tag,omitempty"` // the tag a resolve resolved, whose record is TagRecord
	TagRecord *cache.TagRecord    `json:"tag_record,omitempty"`
	// Ran is the run that made the result: locally the Runner's run, and on a coordinator the successful try, from
	// its assignment to its report, so that waiting for a worker and failed tries aren't counted as what it took.
	// A Runner that reports none, as an older worker's, leaves the attempt's own start and end to stand for it.
	Ran *Interval `json:"ran,omitempty"`
}

// Interval is a span of time, from Start to End.
type Interval struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// Output receives what one action prints.
type Output interface {
	// Output passes on what the action's run() steps print to stream: cache.StreamStdout or cache.StreamStderr.
	// data is valid only during the call.
	Output(stream byte, data []byte)
}

// Joiner is an Output that a Runner tells, before the action runs, whose attempt runs it: its own, with nil, or the
// one in flight of the same key that it attached to, with the Output of the job that started that attempt.
type Joiner interface {
	Join(starter Output)
}

// OutputFunc is an Output that calls itself.
type OutputFunc func(stream byte, data []byte)

// Output calls the function.
func (f OutputFunc) Output(stream byte, data []byte) {
	f(stream, data)
}

// Runner executes actions.
// The Scheduler and the Runner share no state but the content store; the Runner writes no record.
type Runner interface {
	// Run executes req: it materializes the action's inputs from the stores, runs its steps,
	// publishes its artifact, and returns what to record, which the caller writes.
	// A step that fails is reported as a StepError.
	Run(ctx context.Context, req Request, out Output) (*Report, error)
}

// Checker checks that the artifacts a cached result names are present where it names them.
// The local executor checks its container store; a coordinator checks its registry and stores.
type Checker interface {
	// Check reports why result, published for the action a, can't be used, if it can't:
	// an artifact it names, such as its image or its files, may be gone or corrupt.
	// A store that can't be reached is an error, which fails the lookup, rather than a problem with the result.
	Check(ctx context.Context, a *Action, result *cache.ActionResult) (problem, err error)
}

// StepError says that the step at index Step of an action failed with Err.
// Hint explains a likely cause, such as a missing emulator, or is "";
// Cleanup is a failure to remove the action's container afterwards, or nil;
// Log is what the attempt printed, saved to the content store, if anything was.
type StepError struct {
	Step    int
	Err     error
	Hint    string
	Cleanup error
	Log     *cache.Blob
}

// Error describes the failure by the step's index; the Scheduler names the step as the BUILD file wrote it.
func (e *StepError) Error() string {
	msg := fmt.Sprintf("step %d failed: %s", e.Step, e.message())
	if e.Hint != "" {
		msg += "; " + e.Hint
	}
	return msg
}

// message describes the step's failure, and the cleanup failure after it, if there was one.
func (e *StepError) message() string {
	if e.Cleanup == nil {
		return e.Err.Error()
	}
	return e.Err.Error() + "; removing its container: " + e.Cleanup.Error()
}

// Unwrap returns the step's error.
func (e *StepError) Unwrap() error {
	return e.Err
}

// loggedError is a failure of an attempt other than at a step, such as its cancellation
// or a failure to collect its output or commit its image, with what the attempt printed, saved.
type loggedError struct {
	err error
	log *cache.Blob
}

// WithLog returns err with log, the attempt's saved output, or err alone if no log was saved.
func WithLog(err error, log *cache.Blob) error {
	if log == nil {
		return err
	}
	return &loggedError{err: err, log: log}
}

// Error describes the failure.
func (e *loggedError) Error() string {
	return e.err.Error()
}

// Unwrap returns the failure.
func (e *loggedError) Unwrap() error {
	return e.err
}

// Scratch is the name buildah starts an empty image from, as in a Dockerfile's "FROM scratch".
const Scratch = "scratch"

// StoreProblem tells a store's err apart: content that is missing, corrupt or too large makes a result unusable,
// described by what, while any other error means the store couldn't be reached, which fails the operation.
func StoreProblem(what string, err error) (problem, unavailable error) {
	if errors.Is(err, cache.ErrMissing) || errors.Is(err, cache.ErrCorrupt) || errors.Is(err, cache.ErrOverLimit) {
		return fmt.Errorf("%s: %w", what, err), nil
	}
	return nil, err
}

// failure is a job's failure as data, which the client renders against its graph, as an error that the Scheduler
// describes against its own; Unwrap gives the cause, so that errors.Is tells a corrupt input.
type failure struct {
	api.Failure
	graph *graph.Graph
	cause error
}

// Error describes the failure as the client would.
func (f *failure) Error() string {
	return f.Describe(f.graph)
}

// Unwrap returns the cause.
func (f *failure) Unwrap() error {
	return f.cause
}

// failed returns err, from running the node ref, as a failure naming the node, with the attempt's log if it has one.
func (s *Scheduler) failed(ref graph.Ref, err error) error {
	var f *failure
	if errors.As(err, &f) {
		return err
	}
	f = &failure{
		Nodes:   []graph.Ref{ref},
		Message: err.Error(),
		graph:   s.graph,
		cause:   err,
	}
	if logged, ok := errors.AsType[*loggedError](err); ok {
		f.Log = logged.log
	}
	return f
}

// Backend is what a Scheduler reads and runs through: the stores, the check of cached results against where their
// artifacts are, and the Runner, which executes what must run.
type Backend struct {
	Content cache.ContentStore
	Records cache.RecordStore
	Checker Checker
	Runner  Runner
}

// Options is how a Scheduler runs a graph, beyond the graph itself.
type Options struct {
	Rebuild   bool      // run the roots again, but for pulls, as api.GraphRequest.Rebuild asks
	Timestamp time.Time // if set, the earliest time that targets which run stamp their files with
	// Bound is how many targets the Scheduler runs at once; 1, or less, runs them one at a time, in node order.
	Bound int
	// Emulate says the build permits run() steps for another platform than the execution platform, which run
	// under emulation; without it, and with OptIn, such a target fails before anything runs.
	Emulate bool
	// OptIn makes emulation need the permission; without it the executor emulates as its binfmt handlers let it,
	// as local builds always have.
	OptIn bool
	// Secrets are the values of the secrets the build was given, by ID, as api.GraphRequest.Secrets has them;
	// each action's request carries those its steps use.
	Secrets map[string][]byte
	// Native names the platforms, as platforms.Format gives them normalized, that the executor runs commands on
	// without emulation, besides the graph's execution platform, which it always does: an action runs on its
	// image's platform if that is one of them, and otherwise on the execution platform. Where it runs is no part
	// of its key. A local executor runs on its own platform alone.
	Native []string
	// Offered, if set, is asked whether the executor now runs commands natively on an image's platform that
	// Native doesn't name, as the walk reaches an action for it; once it says so, the platform is native for the
	// rest of the build. It is called by one goroutine at a time.
	Offered func(platform string) bool
	// Workspace is the name of the workspace the graph was loaded from, as api.GraphRequest.Workspace gives it,
	// which keys its targets' history with their graph.Node.Target, an unnamed workspace keeping none, and which each
	// target's Request carries, to choose its tool caches.
	Workspace string
	// NoToolCaches gives each attempt the job starts empty tool caches of its own, as api.GraphRequest.NoToolCaches
	// asks; each target's Request carries it.
	NoToolCaches bool
}

// Scheduler walks a graph in dependency order, resolving each node's inputs, computing its key,
// looking its result up, and handing the Runner the actions that must run.
// It holds no state beyond the stores and the Runner, and never opens container storage.
// Its maps are written by walk alone, between dispatches, and read by what it dispatches only through the request
// it was given, so that targets running at once share nothing but the stores.
type Scheduler struct {
	graph   *graph.Graph
	content cache.ContentStore
	records cache.RecordStore
	checker Checker
	runner  Runner
	events  Events
	opts    Options
	rebuild map[graph.Ref]bool // the roots to run again; a pull among them says that vamos update refreshes it

	corrupt map[digest.Digest]bool   // blobs found corrupt in this job, which a task that makes them rewrites
	pinned  map[string]digest.Digest // the index each tag resolved to in this job, so every platform shares it
	images  map[graph.Ref]builtImage // the images of pulls and layers, once they are ready
	trees   map[graph.Ref]setTree    // the files of tasks, once they have run
	indexes map[graph.Ref][]api.Manifest
	// native names the platforms that commands run on natively: Options.Native, the execution platform and those
	// that Options.Offered said were; the walk alone reads and writes it.
	native map[string]bool

	// handled, if set, is called by walk once it has handled each completion,
	// so that a test can order what it releases after what the walk has seen.
	handled func(completion)
}

// builtImage is the image of a pull or a layer, once it is ready: in the executor's image store, or at a location.
type builtImage struct {
	id        string           // its image ID, or Scratch
	platform  string           // as platforms.Format gives it; "" for Scratch
	epoch     time.Time        // when it was made; files that targets add to it are stamped with this, or a later epoch
	locations []cache.Location // where its bytes are
	index     digest.Digest    // a pull's: the manifest its reference named, which target history keeps
}

// setTree is the files of a task, once they are in the content store.
type setTree struct {
	tree  cache.Blob // the files, as a tree
	epoch time.Time  // as for builtImage
}

// New returns a Scheduler of g, through b, reporting to ev, run as opts says.
func New(g *graph.Graph, b Backend, ev Events, opts Options) *Scheduler {
	again := map[graph.Ref]bool{}
	for _, ref := range g.Roots {
		again[ref] = opts.Rebuild
		// An index is built by building its manifests.
		if idx := g.Node(ref).Index; idx != nil {
			for _, m := range idx.Manifests {
				again[m] = opts.Rebuild
			}
		}
	}
	native := map[string]bool{g.ExecPlatform: true}
	for _, p := range opts.Native {
		native[p] = true
	}
	return &Scheduler{
		graph:   g,
		content: b.Content,
		records: b.Records,
		checker: b.Checker,
		runner:  b.Runner,
		events:  ev,
		opts:    opts,
		rebuild: again,
		corrupt: map[digest.Digest]bool{},
		pinned:  map[string]digest.Digest{},
		images: map[graph.Ref]builtImage{
			graph.Scratch: {id: Scratch, epoch: time.Unix(0, 0)}, // buildah starts an empty image from this name
		},
		trees:   map[graph.Ref]setTree{},
		indexes: map[graph.Ref][]api.Manifest{},
		native:  native,
	}
}

// Run resolves the graph's pulls first, so a bad image name is reported before any slow target runs,
// then runs its layers, tasks and indexes in dependency order, and returns a result for each root.
func (s *Scheduler) Run(ctx context.Context) ([]api.Result, error) {
	if err := s.walk(ctx); err != nil {
		return nil, err
	}
	var results []api.Result
	for _, ref := range s.graph.Roots {
		res := api.Result{Node: ref}
		switch n := s.graph.Node(ref); {
		case n.Pull != nil, n.Layer != nil:
			img := s.images[ref]
			res.Image, res.Locations = img.id, img.locations
		case n.Index != nil:
			res.Index = s.indexes[ref]
		case n.Task != nil && n.Task.Output != nil:
			t := s.trees[ref]
			res.Files, res.Epoch = &t.tree, t.epoch.Unix()
		}
		results = append(results, res)
	}
	return results, nil
}

// completion is what running one node reports back to the walk.
type completion struct {
	ref       graph.Ref
	result    *cache.ActionResult // a pull's, layer's or task's; nil for an index
	manifests []api.Manifest      // an index's
	err       error
	// span is the target's span, still open, when err is one the walk may recover from, so that the walk, which
	// alone knows whether it tries the target again, says so before it ends it.
	span *tracing.Active
}

// walk runs every node of the graph, each once its dependencies are done, as many at once as the bound allows,
// the lowest node first among those ready, so that a bound of one runs them in node order.
// Every pull resolves before any target runs, so that a bad image name fails before a slow target,
// and pulls of one tag resolve in order, so that the later ones are pinned to the index the first resolved.
// Once a node fails, nothing more is dispatched, what runs is waited for, so that it publishes what it made
// and the job produces no event after it ends, and the first failure is returned.
// A target that finds the files of a task it adds corrupt in the content store has that task run again,
// replacing its result and every file of its tree, and is then tried again; a task is regenerated once at most,
// so that nothing loops, and a target that started before the regeneration ended is simply tried again.
// The files of a glob are not regenerable: the job fails, and the client that still has the project
// may capture and submit them again.
// Nor is a failure whose container couldn't be removed: a later success would hide it, so the job fails with it.
func (s *Scheduler) walk(ctx context.Context) error {
	g := s.graph
	// Every pull is a dependency of every other node; rather than an edge each, the pulls left are counted,
	// so that a graph's dependencies grow with its edges, not with its pulls times its targets.
	pullsLeft := 0
	for _, n := range g.Nodes {
		if n.Pull != nil {
			pullsLeft++
		}
	}
	dependents := make([][]graph.Ref, len(g.Nodes))
	lastOfTag := map[string]graph.Ref{} // the last pull of each record, by its name
	done := make([]bool, len(g.Nodes))
	why := map[graph.Ref]string{} // why a layer or task runs though it may be cached, if it must
	for i, n := range g.Nodes {
		ref := graph.Ref(i)
		switch {
		case n.Source != nil:
			done[i] = true // its files are in the content store already
		case n.Pull != nil:
			// Pulls that share a record resolve in turn, so that each adds its platform to what the last wrote:
			// those of a tag, and those pinned to a manifest, of whichever tag.
			record := recordName(n.Pull.Image, n.Pull.Digest)
			if prev, ok := lastOfTag[record]; ok {
				dependents[prev] = append(dependents[prev], ref)
			}
			lastOfTag[record] = ref
		default:
			for _, r := range n.Refs() {
				if r != graph.Scratch {
					dependents[r] = append(dependents[r], ref)
				}
			}
			if n.Index == nil && s.rebuild[ref] {
				why[ref] = "rebuilding"
			}
		}
	}
	waiting := make([]int, len(g.Nodes)) // how many of each node's dependencies, but the pulls, aren't done
	for i, ds := range dependents {
		if !done[i] {
			for _, d := range ds {
				waiting[d]++
			}
		}
	}

	bound := max(s.opts.Bound, 1)
	running := make([]bool, len(g.Nodes))
	started := make([]int, len(g.Nodes)) // when each node last started, by seq
	finished := map[graph.Ref]int{}      // when each node last finished, by seq
	regenerated := map[graph.Ref]bool{}  // the tasks run again because their files were found corrupt
	seq := 0
	completions := make(chan completion)
	active := 0
	var failed error
	ready := func(i int) bool {
		return !done[i] && !running[i] && waiting[i] == 0 && (pullsLeft == 0 || g.Nodes[i].Pull != nil)
	}
	// queue holds the nodes that became ready, lowest first; one that is no longer ready when it comes up is
	// skipped, so that a node is queued whenever it may have become ready, without checking whether it is queued.
	queue := &refHeap{}
	enqueue := func(i int) {
		if ready(i) {
			heap.Push(queue, i)
		}
	}
	for i := range g.Nodes {
		enqueue(i)
	}
	// setDone marks the node i done or not, counting it for the nodes that depend on it, and queues what it readies.
	setDone := func(i int, d bool) {
		done[i] = d
		for _, r := range dependents[i] {
			if d {
				waiting[r]--
				enqueue(int(r))
			} else {
				waiting[r]++
			}
		}
		if g.Nodes[i].Pull != nil && d {
			// Pulls are never undone: only tasks are made again.
			if pullsLeft--; pullsLeft == 0 {
				for j := range g.Nodes {
					enqueue(j)
				}
			}
		}
	}
	for {
		for failed == nil && active < bound {
			for queue.Len() > 0 && !ready((*queue)[0]) {
				heap.Pop(queue)
			}
			if queue.Len() == 0 {
				break
			}
			i := heap.Pop(queue).(int)
			ref := graph.Ref(i)
			// A cancelled job starts nothing more; what has run stands, and the node that would have run names it.
			// Nor does one whose demand was withdrawn, for want of a client: what runs finishes and publishes.
			if err := ctx.Err(); err != nil {
				failed = s.failed(ref, err)
				break
			}
			select {
			case <-Withdrawn(ctx):
				failed = s.failed(ref, ErrWithdrawn)
			default:
			}
			if failed != nil {
				break
			}
			seq++
			started[i], running[i] = seq, true
			active++
			start := s.prepare(ref, why[ref], regenerated[ref])
			go func() { completions <- start(ctx) }()
		}
		if active == 0 {
			break
		}
		c := <-completions
		active--
		running[c.ref] = false
		seq++
		retried := false // the target is tried again, once an input is made again
		switch from, ok := s.regenerable(c.err); {
		case c.err == nil:
			finished[c.ref] = seq
			s.record(c)
			setDone(int(c.ref), true)
		case failed != nil:
			// The first failure is the job's.
		case !ok:
			failed = c.err
		case !regenerated[from]:
			regenerated[from] = true
			// Every file of the old tree is written again, since any of them could be corrupt in the same way.
			if t, terr := cache.ReadTree(ctx, s.content, s.trees[from].tree); terr == nil {
				for _, b := range t.Files() {
					s.corrupt[b.Digest] = true
				}
			}
			why[from] = "building again, since its cached files are corrupt: " + c.err.Error()
			setDone(int(from), false) // the target waits for it, and is then tried again
			enqueue(int(from))
			retried = true
		case !done[from] || started[c.ref] < finished[from]:
			// The task is being made again, or was while the target ran: the target is tried again as it is.
			enqueue(int(c.ref))
			retried = true
		default:
			failed = c.err
		}
		if c.span != nil {
			// Retried only if anything more may start: a cancelled or withdrawn job starts nothing.
			outcome := failedOutcome(ctx)
			select {
			case <-Withdrawn(ctx):
			default:
				if retried && ctx.Err() == nil {
					outcome = outcomeRetried
				}
			}
			c.span.Set("outcome", outcome)
			c.span.EndWith(c.err)
		}
		if s.handled != nil {
			s.handled(c)
		}
	}
	if failed != nil {
		return failed
	}
	for i, n := range g.Nodes {
		if !done[i] {
			return fmt.Errorf("node %d (%s) was never ready to run", i, n.Desc)
		}
	}
	return nil
}

// refHeap is a min-heap of node indexes, through container/heap.
type refHeap []int

func (h refHeap) Len() int           { return len(h) }
func (h refHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h refHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *refHeap) Push(x any)        { *h = append(*h, x.(int)) }

// Pop removes and returns the last element, as container/heap requires.
func (h *refHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// regenerable reports whether err, from running a target, says that the files an add() step adds are corrupt
// and were made by a task, which can make them again, and if so returns that task.
func (s *Scheduler) regenerable(err error) (graph.Ref, bool) {
	var ie *inputError
	if !errors.As(err, &ie) || !errors.Is(err, cache.ErrCorrupt) || ie.cleanup != nil {
		return 0, false
	}
	if s.graph.Node(ie.from).Task == nil {
		return 0, false
	}
	return ie.from, true
}

// inputError says that running a target failed at the step that adds the files of the node from;
// cleanup is the failure to remove the target's container afterwards, or nil.
type inputError struct {
	from    graph.Ref
	err     error
	cleanup error
}

// Error describes the failure.
func (e *inputError) Error() string {
	return e.err.Error()
}

// Unwrap returns the failure.
func (e *inputError) Unwrap() error {
	return e.err
}

// prepare returns what runs the node ref, with why if it is a layer or task that must run though it may be cached,
// Everything the node needs of the Scheduler's state is read here, before it starts; the function returned reads
// only the stores, so that it can run beside other nodes.
// regenerating says it is a task run again because a later target found its cached files corrupt.
func (s *Scheduler) prepare(ref graph.Ref, why string, regenerating bool) func(context.Context) completion {
	n := s.graph.Node(ref)
	switch {
	case n.Pull != nil:
		return s.prepareResolve(ref)
	case n.Index != nil:
		return s.prepareIndex(ref)
	}
	return s.prepareTarget(ref, why, regenerating)
}

// record keeps what the node c.ref made, for the nodes that use it and for the results.
func (s *Scheduler) record(c completion) {
	n := s.graph.Node(c.ref)
	switch {
	case n.Pull != nil:
		if n.Pull.Digest == "" { // a pinned pull's index is its pin, which every pull of its tag has
			s.pinned[n.Pull.Image] = c.result.Index
		}
		s.images[c.ref] = madeImage(c.result)
	case n.Index != nil:
		s.indexes[c.ref] = c.manifests
	case n.Task != nil:
		if n.Task.Output != nil {
			s.trees[c.ref] = setTree{tree: *c.result.Output, epoch: time.Unix(c.result.Epoch, 0)}
		}
	default:
		s.images[c.ref] = madeImage(c.result)
	}
}

// madeImage returns the image that result, a pull's or layer's, made.
func madeImage(result *cache.ActionResult) builtImage {
	return builtImage{
		id:        result.Image.Encoded(),
		platform:  result.Platform,
		epoch:     time.Unix(result.Epoch, 0),
		locations: result.Locations,
		index:     result.Index,
	}
}

// prepareResolve returns what resolves the pull ref: the image its tag names for its platform, from the index the
// lockfile pins it to, if it does, or else the index the tag resolved to earlier in this job, if it did,
// so that every platform's image of one tag comes from one index.
// A pull is never resolved afresh, even rebuilt: vamos update refreshes its pin, which a rebuilt pull says.
func (s *Scheduler) prepareResolve(ref graph.Ref) func(context.Context) completion {
	n := s.graph.Node(ref)
	a := &Action{
		Version:  ActionVersion,
		Kind:     KindResolve,
		Image:    n.Pull.Image,
		Platform: n.Pull.Platform,
		Index:    s.pinned[n.Pull.Image],
	}
	if n.Pull.Digest != "" {
		a.Index, a.Pinned = n.Pull.Digest, true
	}
	runPlatform := s.runPlatform(a.Platform)
	return func(ctx context.Context) (c completion) {
		c.ref = ref
		ctx, span := tracing.StartTrack(ctx, n.Desc, n.Desc, "image", n.Pull.Image, "platform", n.Pull.Platform)
		span.Set(targetArgs(n, kindPull)...)
		defer func() {
			if c.err != nil {
				span.Set("outcome", failedOutcome(ctx))
			}
			span.EndWith(c.err)
		}()
		if a.Pinned {
			span.Set("pinned", a.Index.String())
		}
		if s.rebuild[ref] {
			s.events.Status(ref, "pulls are refreshed by vamos update")
		}
		result, err := s.resolve(ctx, ref, a, runPlatform)
		if err != nil {
			c.err = s.failed(ref, err)
			return c
		}
		img := madeImage(result)
		span.Set("image ID", img.id, "epoch", img.epoch.UTC().Format(time.RFC3339))
		span.Produce(graph.ImageFlow(img.id))
		c.result = result
		return c
	}
}

// recordName returns the name of the record of a pull of image pinned to pin, or of none if pin is "":
// the tag's, image, or the pin's, as PinName gives it.
func recordName(image string, pin digest.Digest) string {
	if pin == "" {
		return image
	}
	return PinName(image, pin)
}

// PinName returns the name that the record of image, a name and tag, pinned to the manifest d is kept under in the
// record store: the image's name with that digest, rather than its tag, so that a pin never reads nor writes the
// tag's own record, and pins of one manifest share what was found out about it, which never changes.
func PinName(image string, d digest.Digest) string {
	named, err := reference.ParseNamed(image)
	if err != nil {
		return image + "@" + d.String() // a graph's images are checked; this keeps the name distinct all the same
	}
	return reference.TrimNamed(named).String() + "@" + d.String()
}

// resolve resolves a, the pull ref's Action: from its record, if it holds a complete instance for the platform
// whose image the Checker finds present, and otherwise through the Runner, which is given the record,
// so that a cached resolve asks the Runner nothing.
// The record is the one Action.RecordName names: the pin's, if a is pinned, and otherwise the tag's;
// a tag's record of another index than the one the job pinned is passed on all the same: the Runner resolves the
// pinned index.
// The Runner runs it on runPlatform, by preference; a pin that the registry won't give is advised to be updated.
func (s *Scheduler) resolve(ctx context.Context, ref graph.Ref, a *Action, runPlatform string) (
	*cache.ActionResult, error) {
	recorded, err := s.records.Tag(ctx, a.RecordName())
	if err != nil {
		return nil, fmt.Errorf("reading the build cache: %w", err)
	}
	if recorded != nil && (a.Index == "" || recorded.Digest == a.Index) {
		if i, ok := recorded.Instances[a.Platform]; ok && i.Complete() {
			result := &cache.ActionResult{
				Image:     i.Image,
				Platform:  i.Platform,
				Index:     recorded.Digest,
				Epoch:     i.Epoch,
				Locations: i.Locations,
			}
			problem, err := s.checker.Check(ctx, a, result)
			if err != nil {
				return nil, fmt.Errorf("reading the build cache: %w", err)
			}
			if problem == nil {
				tracing.Current(ctx).Set("cached", true, "outcome", api.NodeHit)
				jobTraceOf(ctx).Record(api.TraceEntry{Node: ref, Desc: s.graph.Node(ref).Desc, Outcome: api.NodeHit})
				return result, nil
			}
			tracing.Current(ctx).Set("unusable", problem.Error(), "lost", lostReason(problem))
		}
	}
	req := Request{Action: a, Tag: recorded, RunPlatform: runPlatform}
	tracing.Current(ctx).Set("outcome", api.NodeMiss) // unless the Runner says it joined another's attempt
	out := &pullOutput{out: s.output(ref), ref: ref, desc: s.graph.Node(ref).Desc, ctx: ctx,
		span: tracing.Current(ctx)}
	rep, err := s.runner.Run(ctx, req, out)
	if errors.Is(err, ErrPinUnavailable) { // advised here, since jobs that name the pull otherwise share the attempt
		return nil, fmt.Errorf("%w; if the registry no longer has it, vamos update %s pins what the tag names now",
			err, s.graph.Node(ref).Label)
	} else if err != nil {
		return nil, err
	}
	result := rep.Result
	if result == nil || result.Image == "" || result.Platform == "" || result.Index == "" {
		return nil, fmt.Errorf("the resolution of %s reported no image, platform or index", a.Image)
	}
	return result, nil
}

// prepareTarget returns what makes the result of the layer or task ref ready for later targets,
// reusing the result the record store holds for its inputs or else running it.
// If why isn't "", it runs the target even if its result is cached, reporting why, and replaces that result.
func (s *Scheduler) prepareTarget(ref graph.Ref, why string, regenerating bool) func(context.Context) completion {
	n := s.graph.Node(ref)
	a := s.inputs(n)
	base := s.images[n.Base()]
	req := Request{
		Action:    a,
		Key:       a.Key(),
		Epoch:     s.epoch(n),
		Platform:  base.platform,
		Bases:     base.locations,
		Displays:  displays(n),
		Force:     why != "",
		Rewrite:   maps.Clone(s.corrupt), // the Runner's own, as a wire would give it
		Permitted: s.opts.Emulate || !s.opts.OptIn,
		Secrets:   s.secrets(a),
		// Execution metadata, which the key leaves out.
		Workspace:    s.opts.Workspace,
		NoToolCaches: s.opts.NoToolCaches,
	}
	req.RunPlatform = s.runPlatform(req.ImagePlatform())
	req.CacheEnvironments = s.cacheEnvironments(n, &req)
	// The refusal is made here, since it names the platforms native now, which only the walk reads.
	var refused error
	if platform := s.emulates(&req); platform != "" {
		req.Emulated = true
		refused = s.emulationRefused(ref, platform)
	}
	forced := s.rebuild[ref] // --rebuild named it
	return func(ctx context.Context) completion {
		var open *tracing.Active
		result, err := s.runCached(ctx, ref, req, base, why, forced, regenerating, refused, &open)
		return completion{ref: ref, result: result, err: err, span: open}
	}
}

// cacheEnvironments returns the environment of each tool cache that the layer or task n mounts, by label,
// as Request.CacheEnvironments describes it, from n's mounts, the list that inputs projects into req's Action:
// the image of the node a mount names, which is among n's bases and so ready, or else of n's base.
// It returns nil if n mounts none.
func (s *Scheduler) cacheEnvironments(n *graph.Node, req *Request) map[string]string {
	mounts := n.Mounts()
	if len(mounts) == 0 {
		return nil
	}
	envs := make(map[string]string, len(mounts))
	for _, m := range mounts {
		switch {
		case m.Environment != nil:
			envs[m.Label] = s.images[*m.Environment].id
		case req.Action.Base != Scratch:
			envs[m.Label] = req.Action.Base
		default:
			// Scratch has no image to tell targets apart by, only the platform their steps run for: a layer's image's,
			// as the key has it, emulated or not, or a task's, which the key leaves out, the executor's.
			platform := req.Action.Platform
			if n.Task != nil {
				platform = req.RunPlatform
			}
			envs[m.Label] = "scratch/" + normalPlatform(platform)
		}
	}
	return envs
}

// normalPlatform returns platform in its normalized form, as linux/arm64 for linux/arm64/v8, or as it is if it can't
// be parsed, which a validated graph's never is.
func normalPlatform(platform string) string {
	p, err := graph.ParsePlatform(platform)
	if err != nil {
		return platform
	}
	return platforms.Format(p)
}

// runPlatform returns the platform that an action whose image is for platform runs on: that one, if commands run
// on it natively, as Options.Offered may say now, and otherwise the execution platform, as for an action without a
// platform, a task on Scratch. Only the walk calls it.
func (s *Scheduler) runPlatform(platform string) string {
	if platform == "" {
		return s.graph.ExecPlatform
	}
	if !s.native[platform] && s.opts.Offered != nil && s.opts.Offered(platform) {
		s.native[platform] = true
	}
	if s.native[platform] {
		return platform
	}
	return s.graph.ExecPlatform
}

// secrets returns the values of the secrets that a's steps use, of those the build was given, or nil if they use none.
func (s *Scheduler) secrets(a *Action) map[string][]byte {
	var values map[string][]byte
	for _, in := range a.Steps {
		for _, secret := range in.Secrets {
			if value, ok := s.opts.Secrets[secret.ID]; ok {
				if values == nil {
					values = map[string][]byte{}
				}
				values[secret.ID] = value
			}
		}
	}
	return values
}

// runCached makes the result of the layer or task ref, whose request is req and whose base is base,
// reusing the result the record store holds for its inputs or else running it.
// It reports which it did, and replays a reused target's output, so a build prints what the target printed.
// If why isn't "", it runs the target even if its result is cached, reporting why, and replaces that result.
// It reports whose attempt a run joined, if the Runner says, so that a target configured alike for several platforms
// isn't taken to build again. refused is its failure if the Runner can't emulate it, or nil if it runs natively.
// regenerating says it runs again because a later target found its cached files corrupt, which loses its result,
// whether or not it is forced too. It leaves its span open, in open, if err is one the walk may recover from, which
// the walk ends, saying whether it does.
func (s *Scheduler) runCached(
	ctx context.Context, ref graph.Ref, req Request, base builtImage, why string, forced, regenerating bool,
	refused error, open **tracing.Active,
) (_ *cache.ActionResult, err error) {
	n := s.graph.Node(ref)
	lost := regenerating // its result was found but can't be used, for attribution
	target := n.Desc
	a, key := req.Action, req.Key
	ctx, span := tracing.StartTrack(ctx, target, target, "key", key.String(), "base", a.Base)
	span.Set(targetArgs(n, a.Kind)...)
	if n.Layer != nil {
		span.Set("platform", n.Layer.Platform)
	}
	defer func() {
		if _, ok := s.regenerable(err); ok {
			*open = span // for the walk to say whether it tries the target again, and end
			return
		}
		if err != nil {
			span.Set("outcome", failedOutcome(ctx))
		}
		span.EndWith(err)
	}()
	status := func(status string) {
		span.Set("status", status)
		s.events.Status(ref, status)
	}
	if regenerating {
		span.Set("lost", lostCorrupt) // its files were found corrupt after it was reused, forced by --rebuild or not
	}
	if why == "" {
		result, log, problem, err := s.lookup(ctx, a, key)
		switch {
		case err != nil:
			return nil, s.failed(ref, fmt.Errorf("reading the build cache: %w", err))
		case result == nil:
			why = "building"
		case problem == nil:
			status("cached")
			span.Set("outcome", api.NodeHit)
			if err := s.replay(ctx, ref, log); err != nil {
				return nil, s.failed(ref, fmt.Errorf("replaying its output from the build cache: %w", err))
			}
			if tracing.Enabled(ctx) { // the args cost more than the hit itself
				span.Set(resultArgs(result)...)
				span.Set(hitArgs(result, span)...)
			}
			s.recordHit(ctx, span, n, a, key, base.index)
			jobTraceOf(ctx).Record(api.TraceEntry{Node: ref, Desc: target, Outcome: api.NodeHit,
				Trace: cloneBlob(result.Trace)})
			if flow := flowOf(result); flow != "" {
				span.Produce(flow) // as the commit or collection that made it would
			}
			return result, nil
		default:
			why = fmt.Sprintf("building, since the cached result can't be used: %v", problem)
			lost = true
			span.Set("lost", lostReason(problem))
		}
	}

	// What can't run is refused before it is reported as running.
	if n.Layer != nil && n.Base() != graph.Scratch && base.platform != n.Layer.Platform {
		return nil, s.failed(ref, fmt.Errorf("its base %s is for %s, not %s; a layer's base must be for its platform",
			s.graph.Node(n.Base()).Label, base.platform, n.Layer.Platform))
	}
	// A regeneration is lost, whether or not it was forced too, as its span says.
	history := s.attributeMiss(ctx, span, n, a, key, base.index, forced && !regenerating, lost)
	out := &targetOutput{s: s, ref: ref, why: why, status: status, ctx: ctx, span: span, cause: history.cause}
	span.Set("outcome", api.NodeMiss) // unless the Runner says it joined another's attempt
	rep, err := s.runner.Run(ctx, req, out)
	if errors.Is(err, ErrEmulationNeeded) && refused != nil {
		// The Runner found no emulating attempt for an unpermitted job to attach to, which it says before the
		// target is reported as running, or the permitted jobs left.
		return nil, refused
	}
	out.Join(nil) // for a Runner that doesn't say whose attempt ran it
	if err != nil {
		return nil, s.describe(ref, key, err)
	}
	if tracing.Enabled(ctx) {
		span.Set(resultArgs(rep.Result)...)
	}
	history.add(ctx, span)
	return rep.Result, nil
}

// targetOutput is the Output of the layer or task ref as it runs: it reports the target's status, why it runs, once
// the Runner says whose attempt runs it, naming the target or build it shares one with, or else before what it
// prints, so that the status comes first.
type targetOutput struct {
	s      *Scheduler
	ref    graph.Ref
	why    string
	status func(string)
	ctx    context.Context // the target's, within its span, which the attempt's cache write is recorded in
	span   *tracing.Active // the target's, which says whose attempt served it
	cause  string          // why it missed, as attribute found it
	once   sync.Once

	mu      sync.Mutex
	starter Output // whose attempt runs it, as the first Join said; nil for its own
}

// Join reports the target's status, as running in the attempt that starter, if not nil, started.
func (o *targetOutput) Join(starter Output) {
	o.once.Do(func() {
		o.mu.Lock()
		o.starter = starter
		o.mu.Unlock()
		why := o.why
		if starter != nil {
			with := "another build"
			if t, ok := starter.(*targetOutput); ok && t.s == o.s {
				with = o.s.graph.Node(t.ref).Desc
			}
			if why == "building" {
				why += ", shared with " + with
			} else {
				why += "; shared with " + with
			}
		}
		o.status(why)
	})
}

// Output passes on what the target prints, after its status.
func (o *targetOutput) Output(stream byte, data []byte) {
	o.Join(nil)
	o.s.events.Output(o.ref, stream, data)
}

// Traced records what became of the target in the job's manifest: the attempt that served it, and its trace.
// The attempt's cache write span is recorded too: by the job that started the attempt as its own, in the target's
// span; by one that joined another job's on the target's shared track, beside where the attempt's spans go; and not
// at all by a target that joined an attempt another target of the same job started, which records it once.
func (o *targetOutput) Traced(t AttemptTrace) {
	o.mu.Lock()
	starter := o.starter
	o.mu.Unlock()
	same, _ := starter.(*targetOutput)
	sameJob := same != nil && same.s == o.s
	trace := jobTraceOf(o.ctx)
	e := t.entry(o.ref, o.s.graph.Node(o.ref).Desc, starter == nil)
	e.Cause = o.cause
	trace.Record(e)
	o.span.Set("outcome", e.Outcome, "attempt", t.ID)
	markJoined(o.span, e.Outcome)
	switch {
	case starter == nil:
		tracing.Relay(o.ctx, asShared(t.Write))
	case !sameJob:
		tracing.Relay(o.ctx, onSharedTrack(t.Write, o.s.graph.Node(o.ref).Desc))
	}
}

// onSharedTrack returns spans, of an attempt another job started, moved to the shared track of the target desc,
// part of no span, since the spans that held them are the other job's, and marked as asShared marks them.
func onSharedTrack(spans []tracing.Span, desc string) []tracing.Span {
	shared := sharedTrack(desc)
	out := asShared(spans)
	for i := range out {
		out[i].Track, out[i].Parent = shared, ""
	}
	return out
}

// asShared returns copies of spans of an attempt, such as its cache write, marked tracing.Shared, as a job keeps
// them: what the attempt's sink was told, which none of the jobs it served need tell again.
func asShared(spans []tracing.Span) []tracing.Span {
	out := make([]tracing.Span, len(spans))
	for i, s := range spans {
		s.Args = maps.Clone(s.Args)
		if s.Args == nil {
			s.Args = map[string]any{}
		}
		s.Args[tracing.Shared] = true
		out[i] = s
	}
	return out
}

// pullOutput is the Output of the pull ref's resolve as it runs, which records what became of the pull in the job's
// manifest once the attempt is done.
type pullOutput struct {
	out  Output
	ref  graph.Ref
	desc string
	ctx  context.Context
	span *tracing.Active // the pull's, which says whose attempt served it

	mu     sync.Mutex
	joined bool // the resolve runs in an attempt another job, or pull, started
}

// Output passes on what the resolve prints.
func (o *pullOutput) Output(stream byte, data []byte) {
	o.out.Output(stream, data)
}

// Join records whether the resolve runs in an attempt that another started.
func (o *pullOutput) Join(starter Output) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.joined = starter != nil
}

// Traced records the attempt that resolved the pull in the job's manifest, with no cause, which a pull has none of,
// and its cache write, if any, as its own.
func (o *pullOutput) Traced(t AttemptTrace) {
	o.mu.Lock()
	started := !o.joined
	o.mu.Unlock()
	e := t.entry(o.ref, o.desc, started)
	jobTraceOf(o.ctx).Record(e)
	o.span.Set("outcome", e.Outcome, "attempt", t.ID)
	markJoined(o.span, e.Outcome)
	if started {
		tracing.Relay(o.ctx, asShared(t.Write))
		return
	}
	tracing.Relay(o.ctx, onSharedTrack(t.Write, o.desc))
}

// emulates returns the platform that the run() steps of req run under emulation for: an image's platform other than
// the one req runs on; or "" if nothing runs emulated.
func (s *Scheduler) emulates(req *Request) string {
	platform := req.ImagePlatform() // a task on Scratch has no platform, and its commands nothing to run
	if platform == "" || platform == req.RunPlatform || !req.RunsCommands() {
		return ""
	}
	return platform
}

// emulationRefused returns the failure of the layer or task ref, whose run() steps would run under emulation for
// platform, which the build doesn't permit: it names the platforms that run commands natively and the ways out.
// Only a coordinator requires the permission, so a worker for the platform is one of them.
func (s *Scheduler) emulationRefused(ref graph.Ref, platform string) error {
	native := "on " + strings.Join(slices.Sorted(maps.Keys(s.native)), ", ")
	if len(s.native) == 1 {
		native = "only " + native
	}
	return &failure{
		Nodes: []graph.Ref{ref},
		Message: fmt.Sprintf("its commands would run under emulation: its image is for %s, and this build "+
			"runs commands %s", platform, native),
		Hint: fmt.Sprintf("give --platform %s to build for the platform that runs them, add a worker for %s, "+
			"or give --emulate to allow emulation", s.graph.ExecPlatform, platform),
		graph: s.graph,
		cause: ErrEmulationNeeded,
	}
}

// ErrEmulationNeeded says that an emulated action can't start, because no job that permits emulation needs it:
// a Runner returns it to a job that lacks the permission and finds no attempt in flight to attach to, and a
// coordinator's runner returns it when it would start or retry an attempt whose permitted jobs have all left.
var ErrEmulationNeeded = errors.New("emulation isn't permitted by any build that needs this")

type demandKey struct{}

// withDemand returns ctx carrying demanded, which reports whether a job that still wants the attempt ctx belongs
// to is attached: one that was neither cancelled nor had its demand withdrawn.
func withDemand(ctx context.Context, demanded func() bool) context.Context {
	return context.WithValue(ctx, demandKey{}, demanded)
}

// Demanded reports whether a job still wants the attempt ctx belongs to, so that a coordinator takes back an attempt
// that waits for a worker once every job that needed it has expired; a context no Sharing made is always wanted.
func Demanded(ctx context.Context) bool {
	demanded, _ := ctx.Value(demandKey{}).(func() bool)
	return demanded == nil || demanded()
}

type permissionKey struct{}

// withPermission returns ctx carrying permitted, which reports whether a job that permits emulation still needs the
// attempt ctx belongs to.
func withPermission(ctx context.Context, permitted func() bool) context.Context {
	return context.WithValue(ctx, permissionKey{}, permitted)
}

// Permitted reports whether a job that permits emulation still needs the attempt ctx belongs to, so that a
// coordinator starts or retries an emulated attempt only then; a context no Sharing made permits everything.
func Permitted(ctx context.Context) bool {
	permitted, _ := ctx.Value(permissionKey{}).(func() bool)
	return permitted == nil || permitted()
}

// ErrWithdrawn fails a job whose demand was withdrawn before every target ran: its client stopped watching it for
// the executor's grace period, or released it; what had started finished and is cached.
var ErrWithdrawn = errors.New("the build expired: no client watched it within the grace period, so nothing more was " +
	"started; what had started is cached, so run the command again")

// describe returns err, from running the Action key of the layer or task ref, as a failure naming the node and,
// for a step's failure, the step, with its log and what to do about corrupt sources.
// A failure at a step that adds files is an inputError, so that walk can tell whose.
func (s *Scheduler) describe(ref graph.Ref, key digest.Digest, err error) error {
	n := s.graph.Node(ref)
	var se *StepError
	if !errors.As(err, &se) || se.Step >= len(n.Steps()) {
		f := &failure{Nodes: []graph.Ref{ref}, Action: key, graph: s.graph, cause: err}
		var logged *loggedError
		switch {
		case se != nil: // a step the node doesn't have: a bug, reported with what is known
			f.Message, f.Hint, f.Log, f.cause = se.message(), se.Hint, se.Log, se.Err
		case errors.As(err, &logged):
			f.Message, f.Log = err.Error(), logged.log
		default:
			f.Message = err.Error()
		}
		return f
	}
	in := n.Steps()[se.Step]
	hint := se.Hint
	if in.From != nil && s.graph.Node(*in.From).Source != nil && errors.Is(err, cache.ErrCorrupt) {
		if hint != "" {
			hint += "; "
		}
		hint += "the project must be captured and submitted again"
	}
	step := se.Step
	described := &failure{
		Nodes:   []graph.Ref{ref},
		Action:  key,
		Step:    &step,
		Message: se.message(),
		Hint:    hint,
		Log:     se.Log,
		graph:   s.graph,
		cause:   se.Err,
	}
	if in.From != nil {
		return &inputError{from: *in.From, err: described, cleanup: se.Cleanup}
	}
	return described
}

// displays returns the steps of n as the BUILD file wrote them.
func displays(n *graph.Node) []string {
	var names []string
	for _, in := range n.Steps() {
		names = append(names, in.Display)
	}
	return names
}

// lookup returns the result that the record store holds for key, the Action a's, with its log,
// and why it can't be used, if it can't, or a nil result if the store has none.
func (s *Scheduler) lookup(ctx context.Context, a *Action, key digest.Digest) (
	_ *cache.ActionResult, log []byte, problem error, err error) {
	_, span := tracing.Start(ctx, "cache lookup", "key", key.String())
	defer func() { span.EndWith(err) }()
	result, err := s.records.Result(ctx, key)
	if err != nil || result == nil {
		span.Set("hit", false)
		return nil, nil, nil, err
	}
	if problem, err = s.checker.Check(ctx, a, result); err != nil {
		return nil, nil, nil, err
	}
	if problem == nil && result.Log != nil {
		log, err = s.content.Read(ctx, *result.Log, cache.MaxLogSize)
		if err == nil {
			err = cache.CheckLog(log)
			if err != nil {
				err = cache.Corrupt(*result.Log, "it isn't a whole log: "+err.Error())
			}
		}
		if err != nil {
			if problem, err = StoreProblem("its output can't be used from the cache", err); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	span.Set("hit", problem == nil)
	if problem != nil {
		span.Set("unusable", problem.Error())
	}
	return result, log, problem, nil
}

// The kind of a pull's target span, whose Action's kind is KindResolve.
const kindPull = "pull"

// The outcomes of a target span whose target ended in an error, beside api.NodeHit, NodeMiss and NodeJoined:
// cancelled if its job was, as a client's interrupt cancels it, and failed otherwise, so that a failure's count holds
// no cancellation.
// A target that found an input's files corrupt is retried, as the walk makes the input again and tries the target
// again in a span of its own, rather than failed, when the walk does so, which it alone decides.
const (
	outcomeFailed    = "failed"
	outcomeCancelled = "cancelled"
	outcomeRetried   = "retried"
)

// failedOutcome returns the outcome of a target span, whose context is ctx, that ended in an error: decided by
// whether its job's context ended, rather than by the error, since a cancelled step may fail with any error, as a
// killed process does, and a timeout of the target's own, as a registry's, is a failure. An expired build, whose
// context lives on, fails, as its job does. It is read as the span ends, so a step that fails just as its job is
// cancelled counts as cancelled, as the job does.
func failedOutcome(ctx context.Context) string {
	if ctx.Err() != nil {
		return outcomeCancelled
	}
	return outcomeFailed
}

// Why a target's cached result was lost, which its span's lost argument says, a bounded set, as metrics count by it.
const (
	lostMissing  = "missing"  // what it names is missing from the store
	lostCorrupt  = "corrupt"  // what it names is corrupt, as found as it was checked or as a later target read it
	lostUnusable = "unusable" // anything else, such as an image no longer where it was
)

// lostReason returns why a result whose problem is problem was lost.
func lostReason(problem error) string {
	switch {
	case errors.Is(problem, cache.ErrMissing):
		return lostMissing
	case errors.Is(problem, cache.ErrCorrupt):
		return lostCorrupt
	default:
		return lostUnusable
	}
}

// markJoined marks span, a target's, as one that joined another's attempt, if outcome says so, so that whoever counts
// joins tells it apart from a miss whatever its outcome then becomes, as a failure of the attempt it joined makes it.
func markJoined(span *tracing.Active, outcome string) {
	if outcome == api.NodeJoined {
		span.Set("joined", true)
	}
}

// targetArgs returns what every target span says of its target n, of kind, so that the spans of targets can be told
// apart from the others without reading their names: its role, kind and configured target.
func targetArgs(n *graph.Node, kind string) []any {
	args := []any{tracing.Role, tracing.RoleTarget, "kind", kind}
	if n.Target != "" {
		args = append(args, "target", n.Target)
	}
	return args
}

// resultArgs returns what a trace records of a target's result: its image or its files, and its epoch.
func resultArgs(result *cache.ActionResult) []any {
	args := []any{"epoch", time.Unix(result.Epoch, 0).UTC().Format(time.RFC3339)}
	if result.Image != "" {
		args = append(args, "image ID", result.Image.Encoded())
	}
	if result.Output != nil {
		args = append(args, "files", result.Output.Digest.String())
	}
	return args
}

// hitArgs returns what a reused result's span says of the run that made it, from its provenance, without reading
// its trace: when it was made, on what platform, how long that took, what reusing it saved, the run's duration less
// the hit's own so far, never below zero, and its attempt's trace; nothing for a result made before Vamos kept
// them.
func hitArgs(result *cache.ActionResult, span *tracing.Active) []any {
	p := result.Provenance
	if p == nil || p.Started.IsZero() {
		return nil
	}
	args := []any{"made", p.Started.UTC().Format(time.RFC3339Nano), "took", p.Took.String(),
		"saved", max(p.Took-span.Elapsed(), 0).String()}
	if p.Platform != "" {
		args = append(args, "made on", p.Platform)
	}
	if result.Trace != nil {
		args = append(args, "attempt trace", result.Trace.Digest.String())
	}
	return args
}

// cloneBlob returns a copy of b, or nil.
func cloneBlob(b *cache.Blob) *cache.Blob {
	if b == nil {
		return nil
	}
	c := *b
	return &c
}

// flowOf returns the key in a trace of what result, a layer's or task's, made, which spans that use it name too,
// or "" for a task without output, which made nothing to use.
func flowOf(result *cache.ActionResult) string {
	switch {
	case result.Output != nil:
		return graph.TreeFlow(*result.Output)
	case result.Image != "":
		return graph.ImageFlow(result.Image.Encoded())
	}
	return ""
}

// inputs returns the Action of the layer or task n: its inputs, which must be ready.
// The files it adds are in the content store, so that the target is built from the files its key describes.
func (s *Scheduler) inputs(n *graph.Node) *Action {
	a := &Action{
		Version: ActionVersion,
		Kind:    KindLayer,
		Base:    s.images[n.Base()].id,
	}
	if n.Task != nil {
		a.Kind = KindTask
		if out := n.Task.Output; out != nil {
			sel := *out.Selection // the Runner's own, which it compiles, rather than the graph's
			a.Source, a.Output = out.Source, &sel
		}
	} else {
		a.Platform = n.Layer.Platform
		a.Command, a.Entrypoint = n.Layer.Command, n.Layer.Entrypoint
	}
	a.ToolCaches = n.ToolCaches()
	for _, in := range n.Steps() {
		entry := StepOf(in)
		if in.From != nil {
			b := s.files(*in.From)
			entry.Files = &b
			// The tree has no times, and the task's epoch can differ for the same files, e.g. after --rebuild.
			if e := s.trees[*in.From].epoch; !e.IsZero() {
				entry.Epoch = e.Unix()
			}
		}
		a.Steps = append(a.Steps, entry)
	}
	return a
}

// files returns the tree of the files of ref, a glob or a task that has run, stored in the content store.
func (s *Scheduler) files(ref graph.Ref) cache.Blob {
	if src := s.graph.Node(ref).Source; src != nil {
		return src.Tree
	}
	return s.trees[ref].tree
}

// replay passes on log, what the cached target ref printed, to its events.
func (s *Scheduler) replay(ctx context.Context, ref graph.Ref, log []byte) error {
	if log == nil {
		return nil
	}
	return replayLog(ctx, s.output(ref), log)
}

// replayLog passes a cached action's log on to out, as the output it printed.
func replayLog(ctx context.Context, out Output, log []byte) error {
	return cache.ReplayLog(ctx, bytes.NewReader(log), StreamWriter{out, cache.StreamStdout},
		StreamWriter{out, cache.StreamStderr})
}

// output returns the events that what the node ref prints goes to.
func (s *Scheduler) output(ref graph.Ref) Output {
	return OutputFunc(func(stream byte, data []byte) { s.events.Output(ref, stream, data) })
}

// StreamWriter passes what is written to it to an action's Output, as the output of one stream.
type StreamWriter struct {
	Out    Output
	Stream byte
}

// Write passes data on.
func (w StreamWriter) Write(data []byte) (int, error) {
	w.Out.Output(w.Stream, data)
	return len(data), nil
}

// epoch returns the time to stamp the files of n's result with when it runs:
// the latest of the epochs of its base and of the tasks whose files it adds, and of the requested timestamp.
func (s *Scheduler) epoch(n *graph.Node) time.Time {
	epoch := s.images[n.Base()].epoch
	if s.opts.Timestamp.After(epoch) {
		epoch = s.opts.Timestamp
	}
	for _, in := range n.Steps() {
		if in.From != nil {
			if e := s.trees[*in.From].epoch; e.After(epoch) {
				epoch = e
			}
		}
	}
	return epoch
}

// prepareIndex returns what makes the result of the index ref: its manifests' images,
// each checked to be for the platform the index asked for, by what its result recorded.
func (s *Scheduler) prepareIndex(ref graph.Ref) func(context.Context) completion {
	n := s.graph.Node(ref)
	var manifests []api.Manifest
	var err error
	for _, m := range n.Index.Manifests {
		img := s.images[m]
		want := s.graph.Node(m).Platform()
		if img.platform != want {
			err = s.failed(ref, fmt.Errorf("the image of %s is for %s, not %s", s.graph.Node(m).Label,
				img.platform, want))
			break
		}
		manifests = append(manifests, api.Manifest{Image: img.id, Platform: want, Locations: img.locations})
	}
	return func(ctx context.Context) completion {
		_, span := tracing.StartTrack(ctx, n.Desc, n.Desc)
		for _, m := range manifests {
			span.Set(m.Platform, m.Image)
		}
		span.EndWith(err)
		return completion{ref: ref, manifests: manifests, err: err}
	}
}

// Failed returns the outcome of a job that err ended: its failure, as data if the scheduler made it so,
// or else by its message alone, and cancelled if the job's cancellation is what caused it.
func Failed(err error) api.Outcome {
	outcome := api.Outcome{Cancelled: errors.Is(err, context.Canceled)}
	if f, ok := errors.AsType[*failure](err); ok {
		outcome.Failure = &f.Failure
	} else {
		outcome.Failure = &api.Failure{Message: err.Error()}
	}
	return outcome
}

// Rewriting is a content store that reports the blobs found corrupt in this run as corrupt even when their size
// is right, so that a task which makes them again writes them again instead of finding them present.
type Rewriting struct {
	cache.ContentStore
	Corrupt map[digest.Digest]bool
}

// Has reports b as corrupt if it was found so in this run.
func (r Rewriting) Has(ctx context.Context, b cache.Blob) error {
	if r.Corrupt[b.Digest] {
		return cache.Corrupt(b, "it was found corrupt earlier in this build")
	}
	return r.ContentStore.Has(ctx, b)
}
