---
title: "Observability"
description: "Built-in build traces (--trace), stored manifests and attempt traces, clock alignment, and coordinator OpenTelemetry trace and metric export."
---

This document covers observability across Vamos in two layers built on the same recorded spans:

1. **Build traces** (`--trace`), which every executor records and stores as content blobs for every job so any build's
   trace can be inspected after the fact.
2. **OpenTelemetry export and metrics**, implemented in [telemetry](../../internal/telemetry/doc.go), which exports
   coordinator job traces and coordinator/worker metrics to external collectors and Prometheus.

## Build traces

Every job records its trace regardless of whether the client passed `--trace`, and stores it as content blobs rather
than streaming spans over the event channel.
Keeping traces in the content store lets any client inspect a build's trace after completion, and lets cache hits
reference the trace of the run that originally produced the cached artifact.

### Capturing and storing traces

Trace recording is split across two scopes—each job and each shared attempt:

- **Job manifest (`api.JobTrace`)**: `sched.ForJob` attaches a recorder to a job and returns a `sched.JobTrace`,
  which collects the job's own spans and an entry for every node that went through the cache.
  Before returning its outcome, the job trims and saves the manifest to the content store (under
  `context.WithoutCancel` and a 10-second bound) and names it in `api.Outcome.Trace` (and serves it via
  `api.Executor.Trace` while the job is remembered).
  If saving fails, the outcome simply names no trace.
- **Attempt trace**: `sched.Sharing` owns each attempt's spans.
  It attaches a dedicated recorder via `tracing.WithRecorderAt`—so the attempt's spans nest under the starting
  target's span and track—and assigns a random 128-bit attempt ID.
  When the runner returns (whether it succeeded or failed), `Sharing` trims and stores the attempt's spans under
  `context.WithoutCancel` and a 10-second bound before publishing results.
  Each layer or task `ActionResult` stores the trace blob in `ActionResult.Trace` alongside `Provenance.Started` and
  `Took` (from `sched.Report.Ran`), allowing later cache hits to report time saved without loading the trace blob.
  `publish`'s `cache write` span is recorded separately and names the trace.
  Every job waiting for the attempt receives the attempt ID, trace blob, and write span via `sched.Traced`—the
  starter places it in the target's span and joiners place it on the target's `(shared)` track; a job that detached
  early learns only the attempt ID.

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

Like `Provenance`, `ActionResult.Trace` is excluded from action keys and is never checked before cache reuse:
a result whose trace blob is missing is still reused normally, leaving only a gap if traced.
`ContentStore.Stat` resolves a blob's size from its digest alone (without verifying bytes) so traces referenced by bare
digest can be opened; all other reads require both digest and size.

### Bounds, costs, and transfer progress

Because every job records traces, `tracing.Enabled` checks do not spare an executor from preparing trace arguments,
so trace-only arguments must stay cheap.
Each recorder retains at most twice `tracing.MaxTraceSize` of spans in memory, and every stored trace is trimmed to
`tracing.MaxTraceSize`.
The 10-second save deadlines depend on the content store honoring its context: a stalled local disk that ignores
cancellation delays job or attempt completion for as long as it stalls.

Span hierarchy, flow endpoints, stored encoding, and trimming rules live in [tracing](../../internal/tracing/doc.go).
Network progress tracking in [transfer.go](../../internal/transfer/transfer.go) wraps `containers/image` progress
events via `blobTracker`; because image configs can report completion without transferring bytes, progress spans
reflect transfer progress rather than an exact byte audit.

### Clock alignment

When assembling a multi-process trace, timestamps from clients, coordinators, and workers must align onto one clock:

- **Local builds**: The local executor shares the client's clock, so the offset is exactly zero.
  Measuring it instead would add up to half a round-trip of error, which under load can place a job's span before the
  client span that started it.
- **Remote clients**: `cli.traceSession` samples `api.Capabilities.Clock` with bounded, unretried requests (retried
  requests skew latency, and a dead coordinator must not block the command) and stores the measured offset in the
  command trace so assembly aligns client and executor spans.
- **Remote workers**: Workers always record spans because every assignment carries a trace.
  Each worker estimates clock skew against the coordinator across heartbeat responses and attaches the estimate taken
  *before the attempt started* to every event batch for that attempt.
  The coordinator relays worker spans (retries included) into the attempt's context shifted by that fixed per-attempt
  offset rather than the latest heartbeat estimate: shifting mid-attempt could move a later step backward past the
  step before it.

## OpenTelemetry export

A coordinator exports each job's trace over OpenTelemetry from the same stored spans.
[telemetry](../../internal/telemetry/doc.go) isolates the OpenTelemetry SDK so no other package imports it except
`coord` and `cli` (which configure it).

### What is exported, and what isn't

A coordinator exports one trace per job (build, push, or publication) rooted at a job span, containing the
coordinator's spans for the job and the spans of the attempts it started, including worker spans.
Client spans are not exported: clients are not long-lived services operators monitor, and a client running under a
CI tracer joins its trace through `TRACEPARENT`.
The local executor and `vamos coordinator --local` export nothing.

Spans are exported when stored rather than as they end—attempt spans once their result is recorded, job spans when
the job returns.
Exported traces therefore match stored traces, including truncation, at the cost of delaying export until the job
finishes.
Exporting each span live on end was rejected because it would have to stay consistent with stored-trace trimming,
and worker spans already arrive relayed in batches.

### Hook points and backpressure

`sched` passes each trimmed snapshot to a `sched.SpanSink` interface implemented by the coordinator's telemetry
bridge (so `sched` never imports OpenTelemetry):

- `Sharing` passes an attempt's spans (with its cache write) once its result is recorded and before any waiting job
  is notified.
- `RunJob` passes a job's spans as the job returns.

Both snapshots are trimmed once and shared identically between the content store and the sink.
The bridge converts snapshots off the build's critical path on a dedicated goroutine feeding the SDK's batch
processor, which blocks the converter rather than silently dropping individual spans.
If queued snapshots exceed a bounded size, the bridge drops the next snapshot and the rest of its job, logging the
drop in the coordinator's log so a trace is truncated cleanly rather than left with holes.
Every span's attributes are bounded so exporter queues remain bounded as well.

### Derived IDs

Trace and span IDs are deterministically derived rather than drawn randomly:

- Trace IDs derive from the coordinator instance and job ID.
- Job span IDs derive from the instance, job ID, and run number (so a build resumed after a restart gets a fresh job
  span within the same trace rather than colliding with its earlier run).
- Attempt span IDs derive from the attempt ID, and all other span IDs derive from the job and Vamos span ID.

Deterministic derivation means a resumed job continues in the same trace and a job joining another's attempt can link
to the attempt's span without querying the starter.
A job joining an outer trace via `TRACEPARENT` adopts the outer trace ID with its job span parented to the outer
span.
Chosen IDs are supplied to the SDK via a context-reading `IDGenerator` (verified by tests against the pinned SDK).
The CLI also writes each job's exported trace ID onto its top-level spans in the `--trace` file so users can jump
directly from a local trace file to the tracing backend.

### Sampling

The coordinator reads `OTEL_TRACES_SAMPLER` itself rather than delegating to the SDK's environment, deciding once per
job at job start before any span exists and keeping or dropping the entire job trace (attempts included).
Ratio samplers hash the trace ID, and an incoming `TRACEPARENT` sampled flag is persisted in the job journal so a
resumed job makes the same sampling decision.

### Links

- **Shared attempts**: A job joining another's attempt links its target span to the attempt's span in the starter's
  trace once `Sharing` has queued the attempt's snapshot for export (before releasing joiners).
  Every job's copy of the attempt's cache write is marked `tracing.Shared` so the attempt's export includes it once;
  if the starter's trace was not sampled, a sampled joiner exports its own copy.
- **Causal flow arrows**: Where a stored trace draws a flow arrow from a producing span to a consuming span, the
  exported consumer links to the producer if it was already exported, looked up through a bounded producer index.
  Client load spans are not exported, so steps adding glob files carry no link.

## Metrics

### Coordinator metrics

Coordinator metrics come from three sources:

1. **Span-derived histograms and cache counters**, measured by the telemetry bridge from every snapshot it receives
   (whether or not its trace is sampled), using the measured span's context so sampled spans attach as exemplars.
   Measurements reflect stored spans (so a trimmed trace may omit dropped spans), and dropped snapshots record
   without exemplars.
2. **State gauges**, read from the worker pool, job table, and stores on collection.
3. **Direct counters** (`coord.Metrics`), incremented where un-spanned events occur.

Every counter initializes at zero for every bounded label combination, and no label carries high-cardinality values
(targets, workspaces, jobs, attempts, workers, or file paths).
Platform labels come from registered workers, which the trusted deployment bounds.

The table below uses Prometheus names; OpenTelemetry names use dots without unit suffixes or `_total`
(for example, `vamos.attempts.duration`).

| Metric | Type | Labels | What it says |
| --- | --- | --- | --- |
| `vamos_attempts_wait_seconds` | histogram | | How long each try of an attempt waited for a worker, counting again the wait of an attempt whose assignment the coordinator didn't send but queued again, as when the worker's poll ended while it was encoded |
| `vamos_attempts_duration_seconds` | histogram | `platform`, `kind`, `outcome` | How long each try ran on its worker, from its assignment, as its body is encoded, to its report, its loss, or the kill the coordinator decided on, before the worker hears of it; `outcome` is `succeeded`, `failed`, `lost` or `killed`, as a try the coordinator's shutdown ended is, and `platform` the worker's, or `any` for work that runs no command; a try whose assignment the coordinator never sent is not counted: one too large to send, killed or withdrawn while it was encoded ends, and one whose worker's poll ended then waits again under a try of the same number; a try sent but whose response failed counts as lost |
| `vamos_attempts_cpu_seconds` | histogram | `platform`, `kind` | The CPU time a try's processes used, as its worker read its cgroup once its subprocess exited |
| `vamos_attempts_memory_peak_bytes` | histogram | `platform`, `kind` | The peak memory charged to a try's cgroup, page cache, tmpfs files and kernel memory included, as its `memory.peak` counts it; reported where the memory controller reaches the worker's cgroups, which it must have been given, and the kernel has that file |
| `vamos_jobs_duration_seconds` | histogram | `kind`, `outcome` | How long each run of a job took; `outcome` is `succeeded`, `failed` or `cancelled` |
| `vamos_cache_hits_total` | counter | `kind` | Targets whose cached result was reused |
| `vamos_cache_misses_total` | counter | `kind`, `cause` | Targets that missed, whether or not their run then succeeded, but for those that joined another's attempt and those retried, counted as their retry, by why: `forced`, `new`, `lost`, `own-inputs`, `upstream`, `dependency`, or `unknown`, as a pull's, which is counted only if it succeeds |
| `vamos_cache_joins_total` | counter | `kind` | Targets that joined another job's attempt, whether or not it then succeeded |
| `vamos_cache_saved_seconds_total` | counter | `kind` | What the runs that hits reused took, less the hits' own time |
| `vamos_cache_lost_total` | counter | `kind`, `reason` | Results found but unusable: `missing`, `corrupt` or `unusable` |
| `vamos_transfer_bytes_total` | counter | `direction` | The bytes of blobs the API accepted, `in`, and sent, `out`, as far as each read went |
| `vamos_store_size_bytes` | gauge | `store` | What the build cache holds, `content` or `records`, once its count of what it held at start is done, which reads each directory's names at once; a directory it couldn't read holds the gauge back until a later collection reads it |
| `vamos_attempts` | gauge | `state`, `platform` | Attempts `queued` for a worker, by the platform they run on, and `running`, by their worker's; `any` for work that runs no command, as its tries are labelled |
| `vamos_workers` | gauge | `platform` | Registered workers, at zero for a configured platform that none serves |
| `vamos_worker_slots` | gauge | `state`, `platform` | The registered workers' slots, `busy` or `free`, at zero for a configured platform that none serves |
| `vamos_builds_waiting` | gauge | `platform` | Builds with an attempt that runs commands waiting for a platform no registered worker runs, by the build that started it, which builds that share it aren't; work waiting for a worker that publishes isn't counted |
| `vamos_jobs_open` | gauge | `kind` | Jobs running: `build`, `push` or `publish` |
| `vamos_jobs_refused_total` | counter | `reason` | Jobs refused: `busy`, `platform`, `version` or `generation` |
| `vamos_attempts_killed_total` | counter | `reason` | Attempts taken back, queued or running: `withdrawn`, as every job that wanted it ended, `demand`, as no build demands it, or `stale`, killed at the heartbeat of an attempt no longer live, as one lost to its lease or run by an instance before a restart, but for one withdrawn, and once for a worker that heartbeats again; what the coordinator's shutdown takes back isn't counted |
| `vamos_reports_rejected_total` | counter | `reason` | Workers' reports refused: `stale` or `generation` |
| `vamos_leases_expired_total` | counter | | Tries lost as their worker's lease expired |
| `vamos_attempts_retries_total` | counter | | Attempts tried again after their worker was lost |
| `vamos_journal_failures_total` | counter | | Writes of the job journal that failed |
| `vamos_events_gaps_total` | counter | | Gaps in a job's events that watches were served, as a watch from before what is kept is |
| `http_server_request_duration_seconds` | histogram | `http_request_method`, `http_route`, `http_response_status_code` | How long the API's requests took, by route, never by path |
| `http_server_request_body_size_bytes` | histogram | as above | The size of the API's requests' bodies |
| `http_server_response_body_size_bytes` | histogram | as above | The size of the API's responses' bodies |

`kind` is a target kind (`layer`, `task`, or `pull`) or a try kind (those plus `push`, `upload`, or `tag`).
Standard Go runtime metrics (`go_*`) are also emitted by OpenTelemetry's runtime instrumentation and are omitted
from the table.

### Worker metrics

Workers export their own counters over OTLP or to the console, initialized at zero.
They export no spans (the coordinator exports all spans) and serve no Prometheus endpoint (to avoid scraping an
ephemeral worker fleet individually).

| Metric | Type | What it says |
| --- | --- | --- |
| `vamos.worker.fenced` | counter | Attempts the worker killed as their lease couldn't be renewed, whose subprocess was still running as the fence came |
| `vamos.worker.events.dropped` | counter | Batches of an attempt's output and spans the coordinator didn't take, which aren't sent again, but for those of an attempt it no longer counts, cancelled or lost |
| `vamos.worker.cgroups.stuck` | counter | Attempts' cgroups that a kill couldn't empty in time, once each |

## Configuration and shutdown

`Setup` reads standard `OTEL_*` variables through a `Getenv` callback supplied by the coordinator—allowing tests to
run multiple coordinators with distinct collectors—and constructs exporters directly rather than via `autoexport`.
Every parsed setting (or its explicit default) is passed to the SDK so process environment values do not override
`Getenv`, though underlying exporters still read unparsed transport settings (such as TLS certificates or
compression) from the process environment.
When nothing is configured, nothing is exported; invalid values fail coordinator startup and name the variable.

OpenTelemetry's error handler for export failures is process-global: the last coordinator to listen replaces it
(relevant only in multi-coordinator tests), and failures occurring before listening use whatever handler is currently
installed.

During coordinator shutdown, running jobs are cancelled before the worker pool closes so they record as cancelled
rather than failed on the pool.
Telemetry shuts down *after* the HTTP API stops: the bridge drains queued snapshots, then all exporters shut down
concurrently within a 10-second timeout so an unreachable collector cannot strand other exporters.
