---
title: "Observability"
description: "Built-in build traces (--trace), stored manifests and attempt traces, clock alignment, and coordinator OpenTelemetry trace and metric export."
---

Vamos builds all of its observability—local `--trace` files, OpenTelemetry distributed traces,
and span-derived metrics with exemplars—on a single pipeline of recorded spans.
Executors record spans for traced jobs and shared attempts, trim them to bounded snapshots,
and write them to the content store.
On a remote coordinator, those same trimmed snapshots also feed the OpenTelemetry bridge.

```mermaid
flowchart LR
    client["Client<br/>(command spans, clock sample)"]
    worker["Worker<br/>(attempt spans, clock-shifted)"]
    sched["sched<br/>(job & attempt snapshots)"]
    store[("Content store<br/>(--trace blobs)")]
    bridge["telemetry bridge<br/>(sched.SpanSink)"]
    otel["OTLP traces"]
    metrics["OTLP / Prometheus<br/>metrics + exemplars"]
    wmetrics["Worker OTLP<br/>counters"]

    client -- "TRACEPARENT / trace read" --> sched
    worker -- "relayed spans" --> sched
    sched -- "trimmed snapshots" --> store
    sched -- "same snapshots" --> bridge
    bridge --> otel
    bridge --> metrics
    worker --> wmetrics
```

Responsibilities are split by component:

- **Local executor** (`vamos build`, `vamos coordinator --local`): records and stores build traces for `--trace`,
  and exports no OpenTelemetry telemetry.
- **Coordinator**: records and stores build traces, exports one OpenTelemetry trace per job,
  and emits coordinator metrics from span snapshots, live state gauges, and direct counters.
- **Workers**: record spans for every assigned attempt,
  relay them to the coordinator shifted onto the coordinator's clock,
  and export a small set of worker-only counters over OTLP or to the console.
- **Clients**: record local command spans for `--trace`, measure clock offset against a remote coordinator,
  and can propagate an outer CI trace via `TRACEPARENT`, but never export OpenTelemetry directly.

Package boundaries keep the OpenTelemetry SDK isolated in [telemetry](../../internal/telemetry/doc.go):
`sched` records and trims spans using [tracing](../../internal/tracing/doc.go)
and passes snapshots through an abstract `sched.SpanSink`,
so only `coord` and `cli` import or configure `telemetry`.

## Build traces

Every build, push, publish, and local export job records a trace regardless of whether the client passed `--trace`;
prune jobs return without one because pruning clears the content store.
Rather than streaming spans over the live event channel, executors store traces as immutable blobs in the content store.
Keeping traces in the content store lets any client inspect a build after it finishes,
and lets later cache hits point back to the trace of the run that originally produced the cached artifact.

### Two-scope trace model

Because multiple jobs can share a single target execution, trace recording is split across two scopes:

- **Job manifest (`api.JobTrace`)**: owns the spans for one job
  and lists an entry for every node that passed through the cache
  (referencing the attempt trace that produced or satisfied it).
- **Attempt trace**: owns the spans for one shared execution attempt, independent of how many jobs waited on it.

```mermaid
sequenceDiagram
    participant C as Client
    participant J as sched.JobTrace
    participant S as sched.Sharing
    participant W as Runner or worker
    participant CS as Content store

    C->>J: Submit, ForJob records the job's spans
    J->>S: Run a target's action
    S->>W: Run with the attempt's own recorder
    W-->>S: spans as they end, shifted onto coordinator's clock
    S->>CS: store attempt trace, before result names it
    S-->>J: Traced: attempt ID, trace, and cache write span
    J->>CS: store job manifest, before outcome
    J-->>C: Outcome naming the manifest
```

### Capturing and storing traces

- **Job manifests**: `sched.ForJob` attaches a recorder to a job and returns a `sched.JobTrace`.
  Before returning its outcome,
  the job trims and saves the manifest to the content store under `context.WithoutCancel` with a 10-second timeout,
  names the blob in `api.Outcome.Trace`,
  and serves it via `api.Executor.Trace` while the job remains remembered.
  If saving fails, the outcome simply omits the trace.
- **Attempt traces**: `sched.Sharing` owns each attempt's spans.
  It attaches a dedicated recorder via `tracing.WithRecorderAt`—so the attempt's spans
  nest under the starting target's span and track—and assigns a random 128-bit attempt ID.
  When the runner returns (whether it succeeded or failed),
  `Sharing` trims and stores the attempt's spans under `context.WithoutCancel` with a 10-second timeout
  before publishing results.
  Each layer or task `ActionResult` stores the trace blob in `ActionResult.Trace`
  alongside `Provenance.Started` and `Took` (from `sched.Report.Ran`),
  allowing later cache hits to report time saved without loading the trace blob.
  `publish`'s `cache write` span is recorded separately and names the trace.
  Every job waiting on the attempt receives the attempt ID, trace blob, and write span
  via `sched.Traced`—the starter places it in the target's span and joiners place it on the target's `(shared)` track;
  a job that detached early learns only the attempt ID.

Like `Provenance`, `ActionResult.Trace` is excluded from action keys and is never verified before cache reuse:
a cached result whose trace blob is missing is still reused normally, leaving only a gap if traced.
`ContentStore.Stat` resolves a blob's size from its digest alone (without verifying bytes)
so traces referenced by bare digest can be opened;
all other reads require both digest and size.

### Clock alignment

Assembling a multi-process trace requires aligning timestamps from clients, coordinators, and workers
onto a single clock:

- **Local builds**: the local executor shares the client's clock, so the offset is exactly zero.
  Measuring it instead would introduce up to half a round-trip of error,
  which under load can place a job's span before the client span that started it.
- **Remote clients**: `cli.traceSession` samples `api.Capabilities.Clock` with bounded, unretried requests
  (retried requests skew latency, and a dead coordinator must not block the command)
  and stores the measured offset in the command trace so assembly aligns client and executor spans.
- **Remote workers**: workers always record spans because every assignment carries a trace.
  Each worker estimates clock skew against the coordinator across heartbeat responses
  and attaches the estimate taken *before the attempt started* to every event batch for that attempt.
  The coordinator relays worker spans (including retries) into the attempt's context
  shifted by that fixed per-attempt offset rather than the latest heartbeat estimate,
  because shifting mid-attempt could move a later step backward past the step before it.

### Bounds, costs, and transfer progress

Because traced jobs always record spans,
`tracing.Enabled` checks do not spare an executor from preparing trace arguments,
so trace-only arguments must stay cheap.
Each recorder retains at most twice `tracing.MaxTraceSize` of spans in memory,
and every stored trace is trimmed to `tracing.MaxTraceSize`.
The 10-second save deadlines rely on the content store honoring its context:
a stalled local disk that ignores cancellation delays job or attempt completion for as long as it stalls.

Span hierarchy, flow endpoints, stored encoding, and trimming rules live in [tracing](../../internal/tracing/doc.go).
Network progress tracking in [transfer.go](../../internal/transfer/transfer.go)
wraps `containers/image` progress events via `blobTracker`;
because image configs can report completion without transferring bytes,
progress spans reflect transfer progress rather than an exact byte audit.

## OpenTelemetry export

A coordinator exports one OpenTelemetry trace per job (build, push, or publication) rooted at a job span,
containing the coordinator's spans for the job and the spans of the attempts it started, including worker spans.
Client spans are not exported: clients are not long-lived services operators monitor,
and a client running under a CI tracer joins its trace through `TRACEPARENT`.
The local executor and `vamos coordinator --local` export nothing.

Spans are exported when stored rather than as they end—attempt spans once their result is recorded,
and job spans when the job returns.
Exported traces therefore match stored traces, including truncation,
at the cost of delaying export until the job finishes.
Exporting each span live on end was rejected because it would have to stay consistent with stored-trace trimming,
and worker spans already arrive relayed in batches.

### Hook points and backpressure

`sched` passes each trimmed snapshot to `sched.SpanSink`, implemented by the coordinator's telemetry bridge:

- `Sharing` passes an attempt's spans (with its cache write)
  once its result is recorded and before any waiting job is notified.
- `RunJob` passes a job's spans as the job returns.

Both snapshots are trimmed once and shared identically between the content store and the sink.
The bridge converts snapshots off the build's critical path on a dedicated goroutine feeding the SDK's batch processor,
which blocks the converter rather than silently dropping individual spans.
If queued snapshots exceed a bounded size, the bridge drops the next snapshot and the rest of its job,
logging the drop in the coordinator's log so a trace is truncated cleanly rather than left with holes.
Every span's attributes are bounded so exporter queues remain bounded as well.

### Sampling

The coordinator reads `OTEL_TRACES_SAMPLER` itself rather than delegating to the SDK's environment.
It decides once per job at job start—before any span exists—and keeps or drops the entire job trace (attempts included).
Ratio samplers hash the trace ID, and an incoming `TRACEPARENT` sampled flag is persisted in the job journal
so a resumed job makes the same sampling decision.

### Derived IDs

Trace and span IDs are deterministically derived rather than drawn randomly:

- **Trace IDs** derive from the coordinator instance and job ID.
- **Job span IDs** derive from the instance, job ID, and run number,
  so a build resumed after a restart gets a fresh job span within the same trace
  rather than colliding with its earlier run.
- **Attempt span IDs** derive from the attempt ID, and all other span IDs derive from the job and Vamos span ID.

Deterministic derivation means a resumed job continues in the same trace
and a job joining another's attempt can link to the attempt's span without querying the starter.
A job joining an outer trace via `TRACEPARENT` adopts the outer trace ID with its job span parented to the outer span.
Chosen IDs are supplied to the SDK via a context-reading `IDGenerator` (verified by tests against the pinned SDK).
The CLI also writes each job's exported trace ID onto its top-level spans in the `--trace` file
so users can jump directly from a local trace file to the tracing backend.

### Links

- **Shared attempts**:
  a job joining another's attempt links its target span to the attempt's span in the starter's trace
  once `Sharing` has queued the attempt's snapshot for export (before releasing joiners).
  Every job's copy of the attempt's cache write is marked `tracing.Shared` so the attempt's export includes it once;
  if the starter's trace was not sampled, a sampled joiner exports its own copy.
- **Causal flow arrows**: where a stored trace draws a flow arrow from a producing span to a consuming span,
  the exported consumer links to the producer if it was already exported, looked up through a bounded producer index.
  Client load spans are not exported, so steps adding glob files carry no link.

## Metrics

Metrics follow two shared rules across the coordinator:

- **Bounded cardinality**: no label carries high-cardinality values
  (targets, workspaces, jobs, attempts, workers, or file paths).
  Platform labels come from registered workers, which the trusted deployment bounds.
- **Zero initialization**: every counter initializes at zero for every bounded label combination
  so rates and alerts behave predictably before the first event occurs.

### Coordinator metrics

Coordinator metrics come from three sources:

1. **Span-derived histograms and cache counters**,
   measured by the telemetry bridge from every snapshot it receives (whether or not its trace is sampled),
   using the measured span's context so sampled spans attach as exemplars.
   Measurements reflect stored spans (so a trimmed trace may omit dropped spans),
   and dropped snapshots record without exemplars.
2. **State gauges**, read from the worker pool, job table, and stores on collection.
3. **Direct counters** (`coord.Metrics`), incremented where un-spanned events occur.

The metrics below use Prometheus names;
OpenTelemetry names use dots without unit suffixes or `_total` (for example, `vamos.attempts.duration`).
`kind` is a target kind (`layer`, `task`, or `pull`) or a try kind (those plus `push`, `upload`, or `tag`).
Standard Go runtime metrics (`go_*`) are also emitted by OpenTelemetry's runtime instrumentation
and are omitted from this list.

#### Attempts and jobs

- **`vamos_attempts_wait_seconds`** — histogram

  Time each try of an attempt waited in the queue for a worker.
  If the coordinator re-queues an attempt because it never sent the assignment
  (for example, when the worker's poll closed while encoding the request),
  the subsequent wait is recorded again.

- **`vamos_attempts_duration_seconds`** — histogram, labels: `platform`, `kind`, `outcome`

  Time each try ran on its worker, measured from assignment (while encoding the request body)
  until the worker reports completion, the worker is lost,
  or the coordinator decides to kill the try (before the worker receives the kill).
  `outcome` is `succeeded`, `failed`, `lost`, or `killed` (including tries ended by coordinator shutdown);
  `platform` is the worker's platform, or `any` for work that runs no commands.
  Tries whose assignment was never sent are omitted:
  if a try is too large, killed, or withdrawn during encoding it simply ends,
  and if the worker's poll closes it re-queues under the same try number.
  A try whose assignment was sent but whose response failed is counted as `lost`.

- **`vamos_attempts_cpu_seconds`** — histogram, labels: `platform`, `kind`

  Total CPU time consumed by a try's processes, read by the worker from the try's cgroup after its subprocess exits.

- **`vamos_attempts_memory_peak_bytes`** — histogram, labels: `platform`, `kind`

  Peak memory charged to a try's cgroup (`memory.peak`), including page cache, tmpfs files, and kernel memory.
  Reported only when the cgroup memory controller is delegated to the worker and the kernel exposes `memory.peak`.

- **`vamos_jobs_duration_seconds`** — histogram, labels: `kind`, `outcome`

  Total duration of each job run.
  `outcome` is `succeeded`, `failed`, or `cancelled`.

#### Cache

- **`vamos_cache_hits_total`** — counter, labels: `kind`

  Targets whose cached result was reused.

- **`vamos_cache_misses_total`** — counter, labels: `kind`, `cause`

  Targets that missed the cache, whether or not their run succeeded,
  excluding targets that joined another job's attempt (counted as joins) and retried targets (counted on the retry).
  `cause` is `forced`, `new`, `lost`, `own-inputs`, `upstream`, `dependency`, or `unknown`.
  Pull misses record `unknown` and are counted only if the pull succeeds.

- **`vamos_cache_joins_total`** — counter, labels: `kind`

  Targets that joined another job's in-flight attempt, whether or not that attempt succeeded.

- **`vamos_cache_saved_seconds_total`** — counter, labels: `kind`

  Cumulative execution time saved by cache hits: the original run duration minus the cache hit's own duration.

- **`vamos_cache_lost_total`** — counter, labels: `kind`, `reason`

  Cached results that were found but unusable.
  `reason` is `missing`, `corrupt`, or `unusable`.

#### Pool, storage, and transfer

- **`vamos_transfer_bytes_total`** — counter, labels: `direction`

  Blob bytes accepted by the API (`in`) and sent by the API (`out`), counted as each read progresses.

- **`vamos_store_size_bytes`** — gauge, labels: `store`

  Total size of the build cache (`content` or `records`), reported once the startup scan finishes.
  The scan lists each directory's entries at once;
  if a directory cannot be read, the gauge is held back until a later collection succeeds.

- **`vamos_attempts`** — gauge, labels: `state`, `platform`

  Current attempts in flight (`queued` or `running`).
  `platform` is the execution platform (`RunPlatform`) while queued
  and the worker's platform while running—so an `arm64` build queued for emulation on `amd64` is labelled `linux/amd64`.
  Work that runs no commands uses `any`, matching its try metrics.

- **`vamos_workers`** — gauge, labels: `platform`

  Currently registered workers per platform.
  Configured platforms with no registered workers are reported as zero.

- **`vamos_worker_slots`** — gauge, labels: `state`, `platform`

  Worker execution slots (`busy` or `free`) per platform.
  Configured platforms with no registered workers are reported as zero.

- **`vamos_builds_waiting`** — gauge, labels: `platform`

  Builds blocked on a command-running attempt for a platform with no registered workers.
  Only the build that started the attempt is counted, not builds sharing it;
  work waiting for a publishing worker is excluded.

- **`vamos_jobs_open`** — gauge, labels: `kind`

  Currently running jobs (`build`, `push`, or `publish`).

#### Refusals, kills, and failures

- **`vamos_jobs_refused_total`** — counter, labels: `reason`

  Refused jobs, by reason: `busy`, `platform`, `version`, or `generation`.

- **`vamos_attempts_killed_total`** — counter, labels: `reason`

  Queued or running attempts cancelled by the coordinator (excluding attempts ended by coordinator shutdown).
  `reason` is `withdrawn` (every job wanting the attempt ended),
  `demand` (no build still demands it),
  or `stale` (a worker heartbeated an attempt that is no longer live,
  such as one whose lease expired or one from before a coordinator restart—excluding withdrawn attempts,
  and counted once per worker even if it heartbeats again).

- **`vamos_reports_rejected_total`** — counter, labels: `reason`

  Worker result reports rejected by the coordinator.
  `reason` is `stale` or `generation`.

- **`vamos_leases_expired_total`** — counter

  Tries lost because their worker's lease expired.

- **`vamos_attempts_retries_total`** — counter

  Attempts retried after their worker was lost.

- **`vamos_journal_failures_total`** — counter

  Failed writes to the job journal.

- **`vamos_events_gaps_total`** — counter

  Event-stream gaps served to job watches—for example, when a client watches from before the retained event buffer.

#### HTTP API

All three HTTP histograms carry the labels `http_request_method`, `http_route`, and `http_response_status_code`.

- **`http_server_request_duration_seconds`** — histogram

  Duration of HTTP API requests, labelled by route pattern rather than raw path.

- **`http_server_request_body_size_bytes`** — histogram

  Size of HTTP API request bodies.

- **`http_server_response_body_size_bytes`** — histogram

  Size of HTTP API response bodies.

### Worker metrics

Workers export their own counters over OTLP or to the console, initialized at zero.
They export no spans (the coordinator exports all spans)
and serve no Prometheus endpoint (to avoid scraping an ephemeral worker fleet individually).

- **`vamos.worker.fenced`** — counter

  Attempts killed by the worker because their lease could not be renewed while the subprocess was still running.

- **`vamos.worker.events.dropped`** — counter

  Output and span batches rejected by the coordinator and not retried,
  excluding batches for attempts the coordinator no longer tracks (cancelled or lost).

- **`vamos.worker.cgroups.stuck`** — counter

  Attempt cgroups that could not be emptied in time after a kill, counted once per attempt.

## Configuration and shutdown

`Setup` reads standard `OTEL_*` variables through a `Getenv` callback supplied by the coordinator—allowing tests
to run multiple coordinators with distinct collectors—and constructs exporters directly rather than via `autoexport`.
Every parsed setting (or its explicit default) is passed to the SDK
so process environment values do not override `Getenv`,
though underlying exporters still read unparsed transport settings (such as TLS certificates or compression)
from the process environment.
When nothing is configured, nothing is exported; invalid values fail coordinator startup and name the variable.

OpenTelemetry's error handler for export failures is process-global:
the last coordinator to listen replaces it (relevant only in multi-coordinator tests),
and failures occurring before listening use whatever handler is currently installed.

During coordinator shutdown, running jobs are cancelled before the worker pool closes
so they record as cancelled rather than failed on the pool.
Telemetry shuts down *after* the HTTP API stops: the bridge drains queued snapshots,
then all exporters shut down concurrently within a 10-second timeout
so an unreachable collector cannot strand other exporters.
