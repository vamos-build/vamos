---
title: "Client/executor protocol"
description: "The api.Executor contract, job types, event streams, and the end-to-end local build sequence."
---

This document defines the communication contract between client and executor: the `api.Executor` interface,
job requests, streaming events, outcomes, and the complete call sequence of a local build.

For how this same contract crosses HTTP to a remote coordinator, see [Remote execution](remote-execution.md).

## Boundary contract

The client/executor boundary is defined in [api](../../internal/api/doc.go).
Every type in `api` consists of plain, JSON-serializable data with no host paths, file descriptors, open files,
or library handles.
File content is addressed by `cache.Blob` digest and container images by image ID and storage locations.
Values cross by copy (enforced via `Clone` methods), so the executor retains no references to client memory.

Secret values are the single exception: `api.GraphRequest.Secrets` is never serialized to JSON,
ensuring plaintext secrets stay strictly in memory within the client process and never cross a network transport.

```mermaid
classDiagram
    direction LR
    class Executor {
        <<interface>>
        +Capabilities(ctx) (Capabilities, error)
        +Submit(ctx, req Request) (JobID, error)
        +Watch(ctx, id, from, fn) error
        +Cancel(ctx, id) error
        +Result(ctx, id) (Outcome, error)
        +Prune(ctx) (JobID, error)
        +Release(ctx, id) error
        +Trace(ctx, id) (cache.Blob, error)
    }
    class Request {
        Graph *GraphRequest
        Push *PushRequest
        Export *ExportRequest
        Publish *PublishRequest
    }
    class Event {
        Position
        Kind: status, output, gap, done
    }
    class Outcome {
        Results
        Pushed / Published / Exported / Pruned
        Failure
        Cancelled
        Trace
    }
    class Local["run.Local"]
    class JSON["apitest.JSON"]

    Executor <|.. Local : builds in-process with buildah
    Executor <|.. JSON : test wrapper
    JSON o-- Executor : round-trips values as JSON
    Executor ..> Request : accepts
    Request ..> Event : job emits
    Event ..> Outcome : terminal event carries
```

Each `api.Request` specifies exactly one job type.
`apitest.Contract` verifies every `api.Executor` implementation against the interface contract,
and `apitest.JSON` wraps an executor to prove all values survive JSON round-tripping without loss.

Failures cross the boundary as structured data (`api.Failure`) naming graph nodes rather than target labels;
the client renders diagnostics against its own graph via `Describe`.

## Job types

Every long-running operation on an executor is submitted as a job, watched for progress events, and terminated by a
final `api.Outcome`:

- **Graph job** (`GraphRequest`): resolves base pulls and builds requested targets in dependency order.
- **Push job** (`PushRequest`): pushes a built image from the executor's storage to a destination registry using
  executor credentials.
- **Publication job** (`PublishRequest`): runs [two-phase publication](container-builds.md#publications)—uploading all
  images by digest first, then writing and verifying tags.
- **Export job** (`ExportRequest`): writes a built image's layers and manifest as blobs into the content store so the
  client finish phase can load it into Docker or write an OCI archive.
- **Prune job** (`Prune`): clears cached artifacts, rejected if any other job is active.

Modeling delivery operations as jobs lets them execute where container images live while reusing the same event
streaming, cancellation, and error reporting machinery.

## Local build sequence

The following sequence diagram traces a complete local `vamos load app` command across `cli`, `load`, the content
store, `run.Local`, `sched.Scheduler`, `localRunner`, and `finish`.

```mermaid
sequenceDiagram
    autonumber
    actor user as User
    participant cli
    participant load
    participant store as Content store
    participant exec as run.Local
    participant sched as sched.Scheduler
    participant runner as localRunner
    participant finish

    user->>cli: vamos load app
    cli->>exec: Capabilities
    exec-->>cli: platforms, graph versions
    cli->>load: Load(request)
    load->>store: put source trees
    load-->>cli: graph
    cli->>store: put graph blob
    cli->>exec: Submit(GraphRequest)
    exec-->>cli: job ID
    exec->>sched: run graph in a job goroutine
    cli->>exec: Watch(job, 0)
    loop each pull, then each ready target
        sched->>sched: compute action key, look up result
        alt cached and checked
            sched-->>cli: status "cached", replayed log
        else must run
            sched->>runner: Run(request)
            runner->>store: read sources, write outputs and log
            runner-->>sched: Report
            sched->>store: record result
            sched-->>cli: status and output events
        end
    end
    sched-->>cli: terminal event with Outcome
    cli->>exec: Submit(ExportRequest)
    exec-->>cli: export job ID
    cli->>exec: Watch(export job, 0)
    exec->>store: write image blobs
    exec-->>cli: terminal event with Outcome
    alt export succeeded
        cli->>finish: deliver image
        finish->>store: read blobs
        finish->>user: image loaded into Docker
    else export failed
        cli->>user: report export error
    end
    cli->>exec: Release(job)
```

How `sched.Scheduler` traverses the graph, shares attempts across concurrent jobs, and manages job lifecycles and
event buffers is detailed next in [Scheduling and concurrency](scheduling.md).
