package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/vamos-build/vamos/internal/api"
	"github.com/vamos-build/vamos/internal/sched"
	"github.com/vamos-build/vamos/internal/tracing"

	imgspecv1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// The paths of the worker-facing API.
const (
	pathWorkers     = "/v1/workers"
	pathAssignments = "/v1/workers/{id}/assignments"
	pathHeartbeat   = "/v1/attempts/{id}/heartbeat"
	pathAttemptOut  = "/v1/attempts/{id}/events"
	pathReport      = "/v1/attempts/{id}/report"
)

// WorkerInfo is what a worker says of itself when it registers.
type WorkerInfo struct {
	Platform      imgspecv1.Platform   `json:"platform"`           // the one its run() steps run on without emulation
	Emulates      []imgspecv1.Platform `json:"emulates,omitempty"` // the platforms it can run under emulation
	Isolation     string               `json:"isolation"`          // how it runs commands, such as "chroot"
	Version       string               `json:"version"`            // of Vamos
	ActionVersion int                  `json:"action_version"`     // what its keys mean; it must be the coordinator's
	Capacity      int                  `json:"capacity"`           // how many attempts it runs at once
	// Publishes says the worker makes a publication's uploads and taggings, which a worker from before them can't.
	Publishes bool `json:"publishes,omitempty"`
}

// Registration is what a coordinator answers a worker's registration with.
type Registration struct {
	ID        string        `json:"id"`        // the worker's, for its calls
	Instance  string        `json:"instance"`  // the coordinator's, so that a worker tells a restart
	Lease     time.Duration `json:"lease"`     // how long an attempt lives without a heartbeat
	Heartbeat time.Duration `json:"heartbeat"` // how often to renew; shorter than the lease
	// CacheRepository is where built layers are pushed, tagged by image ID, such as registry:5000/vamos-cache;
	// "" asks for no push, as a local executor behind a coordinator makes none.
	CacheRepository string `json:"cache_repository,omitempty"`
	// PullThrough maps each upstream registry to the pull-through cache that mirrors it, by host.
	PullThrough map[string]string `json:"pull_through,omitempty"`
	// CacheEpoch is the coordinator's cache epoch as the worker registers, as Assignment.CacheEpoch is, so that a
	// worker learns of a prune even when it is given no work; "" if the coordinator couldn't read it.
	CacheEpoch string `json:"cache_epoch,omitempty"`
}

// Assignment is one attempt for a worker to run.
type Assignment struct {
	Attempt string         `json:"attempt"`
	Request *sched.Request `json:"request,omitempty"` // an action to execute
	Push    *PushWork      `json:"push,omitempty"`    // or a push, upload or tagging to make
	Lease   time.Duration  `json:"lease"`             // how long the attempt lives without a heartbeat
	// Trace, if set, asks the worker to trace the attempt as part of the coordinator's span Parent,
	// so that its spans nest where the coordinator started it.
	Trace *tracing.CallContext `json:"trace,omitempty"`
	// CacheEpoch is the coordinator's cache epoch as the attempt was made: a random ID, 32 lowercase hex digits, new
	// with each prune, under which a worker that keeps tool caches keeps them, so that a prune gives them empty;
	// "" if the coordinator couldn't read it, is from before cache epochs, or has read a later generation's since
	// the attempt was made, as after a prune while it waited, when the attempt's caches are empty.
	CacheEpoch string `json:"cache_epoch,omitempty"`
}

// PushWork is a write to a registry for a worker to make, as its Mode says:
// a push of Result, from its image's locations, to Destination;
// an upload of Result, likewise, to Repository by digest, with no tag, which changes nothing a user sees,
// and so may be made again;
// or the writing of every tag of a publication whose uploads have all succeeded, as Tag says.
type PushWork struct {
	Mode        PushMode   `json:"mode,omitempty"`
	Result      api.Result `json:"result,omitzero"`       // a push's or upload's
	Destination string     `json:"destination,omitempty"` // a push's: a full reference with a tag
	Repository  string     `json:"repository,omitempty"`  // an upload's: a full repository name with no tag or digest
	Tag         *TagWork   `json:"tag,omitempty"`         // a tagging's
}

// PushMode says what a PushWork writes.
type PushMode string

// The modes of PushWork.
const (
	ModePush   PushMode = ""       // a push to a tag
	ModeUpload PushMode = "upload" // an upload by digest
	ModeTag    PushMode = "tag"    // the tags of a publication
)

// TagWork is the tags of a publication to write, once every image is uploaded:
// each image's repository under every tag, naming what was uploaded there.
type TagWork struct {
	Images  []api.PublishImage `json:"images"`  // in the publication's order
	Tags    []string           `json:"tags"`    // in the publication's order
	Uploads []Uploaded         `json:"uploads"` // what was uploaded for each of Images, in its order
}

// Uploaded is what an upload wrote: its manifest, and what that names, an image's ID there or an index's digest.
type Uploaded struct {
	Manifest []byte `json:"manifest"`
	Image    string `json:"image,omitempty"`
	Index    string `json:"index,omitempty"`
}

// Heartbeat is what a worker sends to renew an attempt's lease.
type Heartbeat struct {
	// Clock is how far the worker's clock is ahead of the coordinator's, as the worker estimates it from the
	// answers to its earlier heartbeats, so that the coordinator shifts the attempt's spans onto its own clock;
	// nil before the first answer.
	Clock *tracing.Offset `json:"clock,omitempty"`
}

// HeartbeatAnswer is what a coordinator answers a heartbeat with.
type HeartbeatAnswer struct {
	Kill  bool      `json:"kill,omitempty"` // the attempt is no longer wanted: kill it and clean up
	Clock time.Time `json:"clock"`          // the coordinator's clock as it answered, for the worker's estimate
}

// AttemptEvents is what an attempt printed and traced since the last batch.
type AttemptEvents struct {
	Output []OutputEvent  `json:"output,omitempty"`
	Spans  []tracing.Span `json:"spans,omitempty"`
	// Clock is how far the worker's clock is ahead of the coordinator's, as the worker estimated it before the
	// attempt started, the same in every batch of the attempt, by which the coordinator shifts the batch's spans onto
	// its own clock, so that they keep the order they ran in: an estimate refined between batches could shift a step
	// before the one it followed. Nil from a worker that sends none, whose spans are shifted by Heartbeat.Clock.
	Clock *tracing.Offset `json:"clock,omitempty"`
}

// OutputEvent is one write of an attempt's run() steps.
type OutputEvent struct {
	Stream byte   `json:"stream"`
	Data   []byte `json:"data"`
}

// AttemptReport is how an attempt ended: a report, a push's outcome, an upload's, a tagging's, or a failure.
type AttemptReport struct {
	Report   *sched.Report `json:"report,omitempty"`
	Pushed   *api.Pushed   `json:"pushed,omitempty"`
	Uploaded *Uploaded     `json:"uploaded,omitempty"`
	// Tagged is a tagging's outcome, as a publish job ends: every destination, and a failure if any tag wasn't
	// written, which is the publication's, not the attempt's.
	Tagged  *api.Outcome          `json:"tagged,omitempty"`
	Failure *sched.AttemptFailure `json:"failure,omitempty"`
	// Usage is what the attempt's processes used, as its cgroup counted it, if the worker could read it; an older
	// worker's report has none.
	Usage *Usage `json:"usage,omitempty"`
}

// Usage is what an attempt's processes used, each part present only if the worker's cgroups count it.
type Usage struct {
	CPUMicros  *int64 `json:"cpu_usec,omitempty"`    // CPU time, in microseconds, from cpu.stat's usage_usec
	MemoryPeak *int64 `json:"memory_peak,omitempty"` // the most memory in use at once, in bytes, from memory.peak
}

// ErrStaleAttempt says that a report or heartbeat is for an attempt the coordinator no longer counts live:
// its lease expired, it was killed, or it was replaced by a retry.
var ErrStaleAttempt = errors.New("the attempt is no longer live")

// Workers is the coordinator's side of the worker-facing API, which Server serves.
type Workers interface {
	// Register adds a worker, returning what it needs to work.
	Register(ctx context.Context, info WorkerInfo) (Registration, error)
	// NextAssignment waits for an attempt for the worker id to run, until ctx ends, when it returns nil, and returns
	// its Assignment encoded as JSON, ending with a newline, at most MaxJSONBody bytes, which the server sends as it
	// is, so that the body a worker reads is the one whose size was checked.
	NextAssignment(ctx context.Context, worker string) ([]byte, error)
	// Heartbeat renews the lease of attempt, and says whether to kill it; ErrStaleAttempt if it isn't live.
	Heartbeat(ctx context.Context, attempt string, beat Heartbeat) (HeartbeatAnswer, error)
	// Events passes on what attempt printed and traced; ErrStaleAttempt if it isn't live.
	Events(ctx context.Context, attempt string, events AttemptEvents) error
	// Report ends attempt with how it ended; ErrStaleAttempt if it isn't live, so that a late report is discarded.
	Report(ctx context.Context, attempt string, report AttemptReport) error
}

// codeStale is the code ErrStaleAttempt crosses as.
const codeStale errorCode = "stale_attempt"

// pollTimeout is how long a worker's wait for an assignment lasts before it answers with none and asks again;
// it is shorter than responseHeaderTimeout, so that an idle poll ends in an answer, not in the client's timeout.
const pollTimeout = 20 * time.Second

// registerWorkers adds the worker-facing handlers to mux, serving w.
func (s *Server) registerWorkers(mux *http.ServeMux, w Workers) {
	mux.HandleFunc("POST "+pathWorkers, func(rw http.ResponseWriter, r *http.Request) {
		var info WorkerInfo
		if err := decodeJSON(r.Body, &info); err != nil {
			writeError(rw, r, fmt.Errorf("decoding the registration: %w", err))
			return
		}
		reg, err := w.Register(r.Context(), info)
		if err != nil {
			writeError(rw, r, err)
			return
		}
		writeJSON(rw, http.StatusCreated, reg)
	})
	mux.HandleFunc("GET "+pathAssignments, func(rw http.ResponseWriter, r *http.Request) {
		streaming, end := s.streaming(r)
		defer end()
		ctx, cancel := context.WithTimeout(streaming, pollTimeout)
		defer cancel()
		body, err := w.NextAssignment(ctx, r.PathValue("id"))
		switch {
		case err != nil && ctx.Err() == nil:
			writeError(rw, r, err)
		case body == nil:
			rw.WriteHeader(http.StatusNoContent)
		default:
			rw.Header().Set("Content-Type", contentJSON)
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write(body) // a worker that has gone has no one else to be told; its attempt's lease runs out
		}
	})
	mux.HandleFunc("POST "+pathHeartbeat, func(rw http.ResponseWriter, r *http.Request) {
		var beat Heartbeat
		if err := decodeJSON(r.Body, &beat); err != nil {
			writeError(rw, r, fmt.Errorf("decoding the heartbeat: %w", err))
			return
		}
		answer, err := w.Heartbeat(r.Context(), r.PathValue("id"), beat)
		if err != nil {
			writeError(rw, r, err)
			return
		}
		writeJSON(rw, http.StatusOK, answer)
	})
	mux.HandleFunc("POST "+pathAttemptOut, func(rw http.ResponseWriter, r *http.Request) {
		var events AttemptEvents
		if err := decodeJSON(r.Body, &events); err != nil {
			writeError(rw, r, fmt.Errorf("decoding the events: %w", err))
			return
		}
		if err := w.Events(r.Context(), r.PathValue("id"), events); err != nil {
			writeError(rw, r, err)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST "+pathReport, func(rw http.ResponseWriter, r *http.Request) {
		var report AttemptReport
		if err := decodeJSON(r.Body, &report); err != nil {
			writeError(rw, r, fmt.Errorf("decoding the report: %w", err))
			return
		}
		if err := w.Report(r.Context(), r.PathValue("id"), report); err != nil {
			writeError(rw, r, err)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})
}

// WorkerClient is a worker's side of the worker-facing API: it calls Workers over HTTP, decoding each assignment.
// Its calls aren't retried on their own: a worker that can't renew a lease must kill the attempt before the lease
// would expire, so it decides for itself what a failure to reach the coordinator means.
type WorkerClient struct {
	c *Client
}

// NewWorkerClient returns a worker's client of the coordinator at base.
func NewWorkerClient(base string) (*WorkerClient, error) {
	c, err := NewClient(base)
	if err != nil {
		return nil, err
	}
	return &WorkerClient{c: c}, nil
}

// Close releases the client's idle connections.
func (w *WorkerClient) Close() error {
	return w.c.Close()
}

// call makes one request with body, if not nil, and decodes the answer into out, if not nil, expecting status.
func (w *WorkerClient) call(ctx context.Context, method, path string, body, out any, status int) error {
	var req *http.Request
	var err error
	if body != nil {
		data, merr := json.Marshal(body)
		if merr != nil {
			return merr
		}
		req, err = w.c.newRequest(ctx, method, path, "", bytes.NewReader(data))
		if req != nil {
			req.Header.Set("Content-Type", contentJSON)
		}
	} else {
		req, err = w.c.newRequest(ctx, method, path, "", nil)
	}
	if err != nil {
		return err
	}
	resp, err := w.c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent && out == nil {
		return nil
	}
	if resp.StatusCode != status {
		return readError(resp)
	}
	if out == nil {
		return nil
	}
	if err := decodeJSON(resp.Body, out); err != nil {
		return &transportError{err: fmt.Errorf("reading the answer: %w", err)}
	}
	return nil
}

// Register registers the worker with the coordinator.
func (w *WorkerClient) Register(ctx context.Context, info WorkerInfo) (Registration, error) {
	var reg Registration
	err := w.call(ctx, http.MethodPost, pathWorkers, info, &reg, http.StatusCreated)
	return reg, err
}

// NextAssignment waits for an attempt to run, returning nil if the coordinator had none within its poll timeout.
func (w *WorkerClient) NextAssignment(ctx context.Context, worker string) (*Assignment, error) {
	req, err := w.c.newRequest(ctx, http.MethodGet, jobPath(pathAssignments, api.JobID(worker)), "", nil)
	if err != nil {
		return nil, err
	}
	resp, err := w.c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
		var a Assignment
		if err := decodeJSON(resp.Body, &a); err != nil {
			return nil, &transportError{err: fmt.Errorf("reading the answer: %w", err)}
		}
		return &a, nil
	}
	return nil, readError(resp)
}

// Heartbeat renews the attempt's lease and learns whether to kill it.
func (w *WorkerClient) Heartbeat(ctx context.Context, attempt string, beat Heartbeat) (HeartbeatAnswer, error) {
	var answer HeartbeatAnswer
	err := w.call(ctx, http.MethodPost, jobPath(pathHeartbeat, api.JobID(attempt)), beat, &answer, http.StatusOK)
	return answer, err
}

// Events sends what the attempt printed and traced.
func (w *WorkerClient) Events(ctx context.Context, attempt string, events AttemptEvents) error {
	return w.call(ctx, http.MethodPost, jobPath(pathAttemptOut, api.JobID(attempt)), events, nil,
		http.StatusNoContent)
}

// Report ends the attempt with how it ended.
func (w *WorkerClient) Report(ctx context.Context, attempt string, report AttemptReport) error {
	return w.call(ctx, http.MethodPost, jobPath(pathReport, api.JobID(attempt)), report, nil, http.StatusNoContent)
}

// IsTransport reports whether err is a failure to reach the coordinator, as opposed to an answer, so that a worker
// tells a partition from a refusal.
func IsTransport(err error) bool {
	return isTransport(err) || isUnreachable(err)
}

// isUnreachable reports whether err says the coordinator couldn't be reached before it ever answered.
func isUnreachable(err error) bool {
	var ue *unreachableError
	return errors.As(err, &ue)
}
