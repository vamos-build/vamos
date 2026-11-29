---
title: "Scheduling and concurrency"
description: "Graph traversal, backend interfaces, attempt sharing across concurrent jobs, job lifecycles, and concurrency rules."
---

This document describes how [sched](../../internal/sched/doc.go) executes target graphs,
deduplicates concurrent attempts, manages job lifecycles and event streams, and synchronizes callbacks.

`sched` walks a target graph in topological order, computes action keys, checks cached results,
dispatches uncached actions to a `Runner`, and records completed outputs.
It imports neither buildah, container storage, nor Starlark.
This separation is a Go package boundary
rather than a separate binary—the single `vamos` executable links all subcommands—and allows the same scheduling engine
to drive both the local executor and a remote coordinator (see [Remote execution](remote-execution.md)).

## Scheduler and backend interfaces

`Scheduler` interacts with storage and execution solely through the interfaces grouped in `sched.Backend`:

```mermaid
classDiagram
    direction TB
    class Scheduler {
        +Run(ctx) ([]api.Result, error)
        -walk()
        -inputs(node) *Action
        -lookup()
        -resolve()
        -epoch()
    }
    class Backend {
        Content ContentStore
        Records RecordStore
        Checker Checker
        Runner Runner
    }
    class Runner {
        <<interface>>
        +Run(ctx, req Request, out Output) (*Report, error)
    }
    class Checker {
        <<interface>>
        +Check(ctx, action, result) (problem, err error)
    }
    class Events {
        <<interface>>
        +Status(node, status)
        +Output(node, stream, data)
    }
    class Sharing {
        attempts in flight by key
        +Run(ctx, req, out) (*Report, error)
    }
    class localRunner["run.localRunner"]

    Scheduler --> Backend
    Scheduler --> Events
    Backend --> Runner
    Backend --> Checker
    Runner <|.. Sharing
    Sharing o-- Runner : wraps
    Runner <|.. localRunner : buildah, in-process
    Checker <|.. localRunner : container store
```

The scheduler and runner exchange self-contained `sched.Request` and `sched.Report` values:

```mermaid
classDiagram
    direction LR
    class Request {
        Action
        RunPlatform, Emulated
        Workspace, CacheEnvironments, NoToolCaches
        Secrets, never encoded
    }
    class Action {
        Version, Kind, Base, Platform
        Image, Index, Pinned
        Steps, Command, Entrypoint
        Source, Output, ToolCaches
        +Key() digest
        +RecordName() string
    }
    class Report {
        Result ActionResult
        Tag, TagRecord
    }
    Request *-- Action
    Request ..> Report : Runner.Run answers with
```

The scheduler and runner share no in-memory state beyond the content store.
A `sched.Request` carries every input an action needs, including the tag record for a pull;
the runner never reads the record store or the target graph directly.
Only `sched.Sharing` writes action results and tag records to the record store,
and only after the runner has published the target's artifacts and returned its `Report`.
This ordering ensures the record store never points to an unpublished artifact;
under concurrent writes, the latest write wins.
The scheduler writes [target history](storage.md#target-history) separately, as history references no artifacts.

## Walking a graph

`Scheduler.walk` executes a graph in two stages:

```mermaid
flowchart TD
    start(["job starts"]) --> pulls["Resolve every pull<br/>(pulls of one tag in order)"]
    pulls --> ready{"Ready targets<br/>and below the bound?"}
    ready -- "no, and nothing runs" --> done(["terminal event"])
    ready -- "yes" --> withdrawn{"Demand<br/>withdrawn?"}
    withdrawn -- "yes" --> drain["Dispatch nothing more,<br/>let what runs finish"]
    withdrawn -- "no" --> key["Compute action key<br/>from inputs"]
    key --> lookup{"Result recorded<br/>for the key?"}
    lookup -- "yes" --> check{"Checker: artifacts<br/>still present?"}
    check -- "yes" --> hit["cached: replay log"]
    check -- "no" --> run
    lookup -- "no" --> run["Sharing.Run:<br/>attach or start attempt"]
    run --> ok{"Succeeded?"}
    ok -- "yes" --> record["Record result"] --> ready
    hit --> ready
    ok -- "no" --> fail["First failure is the job's,<br/>dispatch nothing more"]
    fail --> drain
    drain --> done
```

1. **Pull resolution**: Every base image pull resolves before any build target starts.
   Pulls sharing a record resolve sequentially in declaration order so tag resolution is deterministic.
2. **Target dispatch**: Ready targets whose dependencies have completed
   dispatch concurrently up to `sched.Options.Bound`
   (set to 1 in the local executor, running ready targets sequentially).

When a target fails,
the scheduler stops dispatching new work, lets already-running targets finish and record their results,
and reports the first failure as the job's outcome.
Internal graph-walk maps are mutated exclusively by the main `walk` goroutine between dispatches;
dispatched actions read only their immutable `Request` and the stores.

## Sharing execution attempts

An **attempt** is a single execution of an action.
`sched.Sharing` wraps the backend `Runner`
so concurrent jobs (or multiple nodes within one job) needing the same action key
share a single in-flight attempt instead of duplicating work:

```mermaid
sequenceDiagram
    participant A as Job A
    participant B as Job B
    participant S as Sharing
    participant R as Runner
    participant Rec as Record store

    A->>S: Run(key K)
    S->>R: start attempt for K
    Note over S: A is attached and gets output live
    B->>S: Run(key K), a cache miss
    Note over S: B attaches to the attempt in flight
    R-->>S: Report
    S->>Rec: SetResult(K) once the artifact is published
    S-->>A: result
    S-->>B: result, with the log replayed
```

Sharing enforces these coordination rules:

- **Cache miss attachment**: An ordinary job hitting a cache miss
  attaches to an existing in-flight attempt for the same action key, including one started by a forced rebuild.
- **Forced rebuilds**: For the requested roots and their index members,
  `--rebuild` bypasses cache lookups and never attaches to an existing attempt;
  dependencies can still reuse cached results or attach to in-flight attempts.
  A forced rebuild's new attempt replaces the key's active slot so subsequent jobs attach to the newer execution.
- **Result delivery**: Every attached job receives the attempt's outcome (with logs replayed to late joiners),
  and the latest completed attempt updates the record store.
- **Cancellation**: Cancelling a job detaches it from shared attempts.
  An attempt keeps running while at least one job remains attached and is cancelled only when the last job detaches.
- **Intra-job deduplication**: Distinct nodes in one job with identical action keys
  (such as multiple platform variants of an index sharing an `EXEC_PLATFORM` task)
  share one attempt unless a rebuild is forced.
- **Emulation permission**: A job without emulation permission may attach to an in-flight emulated attempt
  (its output is identical to a cache hit moments later), but cannot start one itself;
  if required, the scheduler reports a platform mismatch error naming both platforms and available resolutions.
  Conversely, a job able to run an action natively never attaches to an emulated attempt—it starts a native attempt
  rather than waiting on an emulator.

## Job lifecycle, events, and demand

`sched.Jobs` owns all active jobs on an executor.
Each job runs in its own goroutine whose context ends only on explicit `Cancel`—the context of `Submit` or `Watch`
governs only that individual call.

Events append to a bounded ring buffer limited by both event count and total output bytes.
Clients consume events by position without blocking execution:

- Watching from a position that has already been evicted emits a `gap` event first,
  naming the earliest retained position.
- A watcher that falls behind the retained window is dropped with `api.ErrFellBehind`
  and reconnects from its last seen position.

A build's **demand** is tracked through active `Watch` connections (and `Release`):

```mermaid
stateDiagram-v2
    [*] --> Watched: Submit, then Watch
    Watched --> Unwatched: last watch closes
    Unwatched --> Watched: Watch again
    Unwatched --> Withdrawn: grace period passes
    Watched --> Withdrawn: Release while running
    Watched --> Cancelled: Cancel
    Unwatched --> Cancelled: Cancel
    Withdrawn --> Finished: running attempts finish, job fails as expired
    Watched --> Finished: terminal event
    Unwatched --> Finished: terminal event
    Cancelled --> Finished: terminal event
    Finished --> Evicted: window after end or last watch, or Release
    Evicted --> [*]: calls answer ErrExpired while remembered
```

When demand is withdrawn, `sched.Withdrawn` tells the walk to dispatch no more targets
while letting in-flight attempts finish and record their results, after which the job fails as expired.
Explicit `Cancel`, by contrast, cancels the job's context immediately and detaches it from all running attempts.
In the local executor, no demand grace period is configured, so jobs never expire from being unwatched.
(How a coordinator configures grace periods, sweeps expired jobs, and cancels un-demanded queued attempts
is described in [Remote execution](remote-execution.md#queueing-fairness-and-demand).)

### Cancellation

Cancellation takes effect at boundaries between non-interruptible operations:
between shell commands in buildah, between file transfers during checkout, between replayed log records,
between directory scans during capture, and between statement evaluations in `BUILD` files.
Calling `Local.Close` cancels all active jobs, waits for their goroutines to exit,
removes lingering container state and temporary files, and returns any errors.

## Concurrency and callbacks

Event producers and consumers do not execute in lockstep with `Scheduler.walk`:
file streaming, container layer extraction, and stdout/stderr delivery run across multiple goroutines,
and multiple jobs can run concurrently on the same executor.

When modifying callbacks, account for three rules:

- Passed data slices may be borrowed and reused once the callback returns.
- Callbacks may be invoked concurrently from multiple goroutines.
- Never invoke user or downstream callbacks while holding an internal mutex, to avoid latency spikes and deadlocks.

Exact synchronization contracts live in the symbol doc comments of `sched.Events`, `blobTracker`, `cache.LogRecorder`,
and `cli.eventPrinter`.
For how traces are captured across jobs and shared attempts, see [Observability](observability.md#build-traces).
For local cache directory locking during builds and pruning,
see [Storage and identity](storage.md#pruning-and-local-locking).
