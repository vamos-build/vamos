---
title: "Remote execution"
description: "Coordinator and workers: their protocols, attempt leasing and worker fencing, crash recovery and Kubernetes deployment."
---

This document describes remote execution in Vamos: the distributed topology of coordinator and workers,
communication protocols, attempt leasing and worker fencing, crash recovery, and Kubernetes deployment.
Instructions for launching the local development environment are in the
[contributor guide](../../.agents/kb/remote-environment.md).

## Distributed topology

Remote execution offloads target execution from developer workstations to a coordinator service and worker pool
sharing a central cache registry and pull-through caching proxy.
The client-side interface remains identical: clients interact with the coordinator through `api.Executor`,
just as they would with a local in-process executor.

The following diagram shows the network topology and interactions between client, coordinator, workers,
and registries.

```mermaid
flowchart LR
    client["vamos client<br/>--coordinator"]
    subgraph env["Trusted network"]
        coordinator["vamos coordinator<br/>coord + remote.Server<br/>content and record stores,<br/>job journal"]
        w1["vamos worker"]
        w2["vamos worker"]
        registry[("cache registry<br/>vamos-cache:‹image ID›")]
        proxy[("pull-through cache")]
    end
    hub[("Docker Hub<br/>and other upstreams")]
    dest[("destination registries")]

    client -- "api.Executor and<br/>ContentStore over HTTP" --> coordinator
    w1 & w2 -- "worker API over HTTP:<br/>register, assignments,<br/>heartbeats, events, reports" --> coordinator
    w1 & w2 -- "push built layers" --> registry
    w1 & w2 -- "pull bases" --> proxy
    proxy --> hub
    coordinator -- "check cache hits" --> registry
    client -- "load, save: read images" --> registry
    client -- "load, save: read bases" --> proxy
    w1 & w2 -- "push, publish" --> dest
```

The distributed topology assigns specific responsibilities to each component:

| Component | Architecture role |
| --- | --- |
| Coordinator | The `vamos coordinator` service, combining [coord](../../internal/coord/doc.go) and [remote](../../internal/remote/doc.go). It schedules submitted graphs across workers, manages shared record and content stores, and validates cache hits against the cache registry. It does not mount container storage or execute actions directly. |
| Worker | The `vamos worker` daemon from [worker](../../internal/worker/doc.go). It executes assigned attempts in isolated subprocesses, pushes built layers to the cache registry, and pulls base images through the pull-through cache proxy. |
| Cache registry | A standard OCI registry holding built layers tagged as `<repository>:<image ID>`. Catalog tag deletion is enabled to support cache pruning. |
| Pull-through cache | A read-only caching proxy mirroring upstream registries (such as Docker Hub) to prevent upstream rate limits. Upstream credentials reside on the proxy. |

Registries are standard CNCF Distribution instances with no proprietary extensions.
The coordinator process never contacts external destination registries directly:
pushes and publications execute on worker nodes using the workers' local credentials.

The coordinator advertises registry access configurations in `api.Capabilities.Registries`.
This configuration maps repository prefixes matching `registries.conf` patterns,
instructing clients where to read completed image outputs.
CLI operations such as `vamos update` and pin recording query upstream registries directly
rather than through caching proxies.

Authentication is not yet implemented; all HTTP endpoints route through `remote.Server.Middleware`
where future authentication layers will reside.
Coordinators and registries must be deployed exclusively within trusted private networks.

## The remote communication package

The internal `remote` package implements client and server adapters for the executor protocol.

The following class diagram shows the interfaces, HTTP handlers, and clients in the `remote` package.

```mermaid
classDiagram
    direction LR
    class Executor["api.Executor"] {
        <<interface>>
    }
    class ContentStore["cache.ContentStore"] {
        <<interface>>
    }
    class Workers["remote.Workers"] {
        <<interface>>
        +Register(info) Registration
        +NextAssignment(worker) encoded Assignment
        +Heartbeat(attempt, beat) HeartbeatAnswer
        +Events(attempt, events)
        +Report(attempt, report)
    }
    class Server["remote.Server"] {
        +Middleware
        +EndStreams()
    }
    class Client["remote.Client"]
    class WorkerClient["remote.WorkerClient"]
    class Coordinator["coord.Coordinator"]
    class Worker["worker.Worker"]
    class Assignment {
        Action request
        or PushWork
    }
    class PushWork {
        Mode: push, upload, tag
    }

    Executor <|.. Client
    ContentStore <|.. Client
    Executor <|.. Coordinator
    Workers <|.. Coordinator
    WorkerClient ..> Workers : calls, decoding each Assignment
    Server o-- Executor
    Server o-- ContentStore
    Server o-- Workers
    Worker --> WorkerClient
    Workers ..> Assignment
    Assignment o-- PushWork
```

Data transfer adheres to strict serialization formats:

- Protocol metadata serializes as JSON matching `api` structures.
- Blobs stream as raw HTTP request bodies, verified by sha256 checksums on both read and write.
  This verification distinguishes transmission corruption from missing objects.
- Subsystem sentinel errors are encoded as structured error codes, ensuring `errors.Is` matches correctly on clients.

### Recovering from disconnected connections

The following sequence diagram shows how `remote.Client` resumes watch subscriptions
and recovers from transient connection drops.

```mermaid
sequenceDiagram
    participant C as remote.Client
    participant S as Coordinator

    C->>S: Capabilities
    S-->>C: instance I, grace period, graph versions
    C->>S: Submit(submission ID X)
    Note over C,S: acknowledgement lost
    C->>S: Submit(X, first sent to instance I)
    S-->>C: the job already accepted for X
    C->>S: Watch(job, 0)
    S-->>C: events 0..n
    Note over C,S: connection drops
    C->>S: Watch(job, n+1), retrying within the grace period
    alt same instance
        S-->>C: events resume, a gap if it restarted
    else another instance, or job unknown
        S-->>C: restarted without the job, watch ends
    else held unwatched past the grace period
        S-->>C: job expired
    end
```

Communication is designed for network fault tolerance:

- Submissions (both `Submit` and `Prune`) include a client-generated UUID.
  If an acknowledgement is lost, resubmitting with the same UUID returns the existing job handle
  without duplicating execution.
- Submissions record the coordinator instance ID;
  a failover coordinator with a different instance ID rejects the retry, preventing ambiguous execution states.
- Idempotent inspection and cancellation operations (`Cancel`, `Release`, and `Result`) operate on an existing `JobID`
  and retry transport failures automatically.
- Blob downloads resume from byte offsets if connections drop during transfer.

## Workers and attempt execution

Workers register their platform architecture, runtime version, concurrency capacity, and supported emulators,
then poll for assignments via long-polling HTTP requests.
Each assigned action executes in a dedicated subprocess of the worker binary within an isolated cgroup,
guaranteeing that process termination catches background processes spawned by build commands.

The following sequence diagram shows the worker lifecycle: registration, assignment polling, lease renewals,
attempt execution, and report delivery.

```mermaid
sequenceDiagram
    participant W as worker.Worker
    participant Co as Coordinator
    participant P as attempt subprocess
    participant Reg as Cache registry

    W->>Co: Register(platform, capacity, emulators)
    loop until the context ends
        W->>Co: NextAssignment
        Co-->>W: Assignment, lease started
        W->>Co: Heartbeat
        Co-->>W: renewed
        W->>P: start in the attempt's cgroup, assignment on stdin
        par output and spans
            P-->>W: lines
            W->>Co: Events, in batches
        and leases
            W->>Co: Heartbeat, carrying clock offset
            Co-->>W: renewed, or kill
        end
        P->>Reg: push built layer by image ID
        P-->>W: report line, last
        W->>W: wait for exit, remove container
        W->>Co: Report
        Co->>Co: Sharing records the result
    end
```

Execution timing enforces strict ordering:

- A worker spawns the attempt subprocess only after its initial lease renewal succeeds,
  compensating for transmission latency during assignment dispatch.
- Output logs and trace spans stream through bounded in-memory buffers;
  if the coordinator slows down, backpressure slows subprocess output rather than exhausting worker memory.
  Live event delivery is best-effort: if sending an event batch over HTTP fails,
  the worker logs the error and discards the batch rather than requeuing it.
- The worker estimates clock skew against the coordinator across heartbeat responses,
  and the coordinator adjusts span timestamps by this offset to align traces accurately.
  Each event batch carries the estimate the worker made before the attempt started, the same for the whole attempt,
  and the coordinator shifts the batch's spans by it rather than by the heartbeats' latest:
  an estimate refined between two batches would move later steps by more than the gap between steps,
  and could place a step before the one it followed.

### Tool caches on workers

The coordinator passes on the client's `--no-tool-caches`, as `sched.Request.NoToolCaches`, with the workspace's name
and each cache's environment, and each assignment carries the coordinator's cache epoch,
unless the coordinator can't read it, the pool has read a newer generation since the attempt was queued,
as a registration or another attempt does after a prune, or the assignment would not fit without leaving it out.
Since a worker polls for one assignment at a time, and takes each one's epoch before it polls again,
no worker is sent an epoch older than one it holds.
A worker started with `--tool-caches` keeps each workspace's [tool caches](storage.md#workers-caches-and-cache-epochs)
under the epoch: its assignment loop chooses each attempt's cache root in memory, which it passes to the subprocess as
`run.AttemptInput.ToolCacheRoot`, and a cleanup loop of its own sets aside every other epoch,
so that a prune on the coordinator gives every worker's caches empty from its next assignment or registration.
The subprocess keeps caches there only for a request whose workspace name is valid.
A worker without the flag gives its runner no cache root, so every attempt mounts empty directories of its own,
made in a `tool-caches/` directory of its buildah container's directory, on the store's volume,
and records each cache as given empty in its result's provenance;
a BUILD file that mounts caches builds the same on a coordinator, only slower.
When either the worker or the coordinator is from a release before cache epochs, every cache is given empty,
as that release always gave it, so they can be upgraded in either order.
The runner deletes an attempt's caches itself before it removes the container, while the lease is still renewed,
since `DeleteContainer` holds the store's locks throughout and would stall the worker's other attempts.
What a killed or crashed attempt leaves goes with its container: `run.RemoveAttempt`, which the worker calls after
every attempt and, on starting, for each one a crash left, deletes the container directory's `tool-caches/` first,
outside the store's locks, then removes the container,
whose own removal tries the delete again if that failed, and returns the
failure, wrapped to say it was the caches. It takes a container whose layer is gone as already unmounted, so that a
removal that failed partway, as one racing a process that a failed kill left writing can, is finished by the next.

Deleting a large temporary cache that a subprocess left, once it crashed or the worker stopped it with a report
still to send, as for output it couldn't read, can outlast the lease.
The coordinator then counts the attempt lost rather than taking its report, retries it while its retry budget allows,
and otherwise fails it as lost rather than with the subprocess's own failure.
That is accepted: it needs large temporary caches left behind with a report still to send, which the runner avoids by
deleting them itself as its attempt ends, so that only a subprocess that ended abnormally, or failed to delete them,
leaves them.

### Leases and monotonic fencing

The coordinator grants execution leases that expire if heartbeats cease.
However, terminating a process does not guarantee immediate exit;
a process in uninterruptible disk sleep may outlive a termination signal and its lease.
The coordinator therefore relies on **monotonic fencing**:
any report submitted after an attempt's lease has expired is permanently rejected.

The following state diagram shows attempt lease states and fencing transitions.

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Assigned: coordinator starts lease
    Assigned --> Running: first renewal answered
    Running --> Running: heartbeat renews
    Running --> Reported: report from a live attempt
    Running --> Killed: answer says kill or stale
    Running --> Fenced: no renewal for a fixed fraction of the lease
    Running --> Lost: coordinator sweeps expired lease
    Fenced --> Cleaned: worker kills processes
    Killed --> Cleaned
    Cleaned --> [*]: container and cgroup removed
    Reported --> [*]
    Lost --> Retried: elsewhere, a bounded number of times
    Retried --> [*]
```

Fencing operates through cooperative timeouts:

- The worker calculates lease expiration using its local monotonic clock.
  It fences an attempt at a conservative fraction of the lease duration,
  measured from when the heartbeat request was *sent*.
  Because the coordinator renews the lease upon receipt,
  this timing ensures that the worker issues the termination signal
  before the coordinator's view of the lease can expire.
- Cgroup cleanup waits a bounded interval for processes to terminate before unlinking the cgroup.
  If processes remain stuck in uninterruptible sleep, cleanup logs a warning and yields;
  re-registering workers clean up residual cgroups during initialization.
- If a heartbeat times out, the worker treats it as a transport failure governed by the monotonic fence.
  If the coordinator explicitly answers that an attempt is stale or cancelled,
  the worker kills the attempt immediately.
- Actions lost due to dead workers are re-queued and dispatched to healthy workers up to a bounded retry limit.
  Digest-based layer uploads in publications can safely be reassigned on worker loss.
  However, final image pushes and publication tag-writing attempts are never reassigned to another worker
  if a worker is lost, because external registry writes may have already succeeded.
  (Within a live attempt, transient network errors during individual registry HTTP calls are retried normally.)

### Assignment

The coordinator dispatches work using balanced scheduling priorities:

1. Actions from builds with the fewest currently running attempts are dispatched first.
2. Older actions within a build take priority over newer ones.

Platform matching guarantees native execution:

- A build treats a platform as native if it was offered when the build was submitted,
  either by configuration (`--offer`) or by a registered worker, or if one is offered later as the build reaches it.
  Command-running actions for a native platform run only on workers of that platform,
  and wait for one if none is currently registered.
- Command-running actions for a platform the build doesn't treat as native
  run on the build's execution platform under emulation.
- An action that runs no command, such as an add-only layer, prefers the same platform as above,
  but may run on any worker while none of that preferred platform is registered.
- Emulated actions are assigned exclusively to workers of the execution platform that advertise an emulator
  for the target architecture.
- A platform, once native for a build, stays native for it: the coordinator records it in the build's journal
  before dispatching work to it, so that after a coordinator restart its actions don't silently fall back to emulation.
  The record is best-effort: if writing it fails, the coordinator logs the failure and still runs the work natively,
  and the platform is carried by the build's next successful record.
  A restart before that record lands may emulate or refuse the build's remaining work for that platform.

If all workers for a required platform disconnect, the build pauses, emits a diagnostic waiting event,
and remains paused until matching workers reconnect or the client cancels the build.

## Coordinator crash resilience

The coordinator maintains runtime state in memory, but persists build state to disk
when configured with `Config.State`.
State is stored in a designated directory containing an `instance` metadata file and individual job records
under `jobs/<id>.json`.
Each record is written to a temporary file, flushed to disk with `sync`, and atomically renamed into place.
This allows active builds to resume transparently after process restarts.

The following diagram shows which coordinator state is preserved in the disk journal versus state
that is discarded and reacquired.

```mermaid
flowchart LR
    subgraph kept["Survives a restart"]
        jobs["admitted jobs and their outcomes"]
        inst["instance ID"]
        subs["submission IDs"]
        plats["platforms each build reached"]
        stores["content and record stores"]
    end
    subgraph lost["Lost"]
        regs["worker registrations"]
        atts["attempts in flight"]
    end
    lost --> again["workers' next requests refused:<br/>they kill what they run and register again"]
    kept --> resume["a resumed build runs again from its start,<br/>and what finished before is a hit"]
```

Journaling enforces specific crash invariants:

- A job's record is written, synced, and renamed into place immediately upon admitting the job,
  before returning the submission response to the client.
  An exclusive lock file (`lock`) in the state directory prevents multiple coordinator processes
  from accessing the state.
- Push, publication, or pruning jobs interrupted by a crash fail immediately upon recovery,
  since partial external registry modifications cannot be safely resumed.
- Intermediate journal updates during execution are best-effort:
  if a disk write fails, the coordinator logs a warning and continues in memory.
  On restart, the job recovers from its last successfully synced checkpoint.
- Critical recovery records—such as updating restart counters or finalizing completed outcomes—must succeed;
  if recovery fails to sync to disk, the coordinator halts startup.
- Recovered event streams begin after the highest event index emitted prior to the restart,
  causing resumed client watch streams to encounter an explicit restart gap event.

## Telemetry

A coordinator exports each job's trace over OpenTelemetry, from the same spans it stores, its workers' among them,
as [observability](observability.md) describes; a resumed job goes on in the same trace, since its IDs are derived.

## Kubernetes deployment

The Helm chart in [remote/helm/vamos](../../remote/helm/vamos/values.yaml) deploys Vamos services to Kubernetes.

The following diagram shows the Kubernetes deployment topology defined in the Vamos Helm chart.

```mermaid
flowchart TB
    subgraph ns["Namespace"]
        coord["StatefulSet: coordinator × 1<br/>volume claim for cache and jobs"]
        subgraph pools["Deployment per worker pool,<br/>or StatefulSet with persistence"]
            wa["workers, linux/amd64<br/>on amd64 nodes"]
            wb["workers, linux/arm64<br/>on arm64 nodes"]
        end
        reg["StatefulSet: cache registry<br/>volume claim"]
        prox["StatefulSet per pull-through cache<br/>volume claim"]
        cm[["ConfigMap: registries.conf"]]
    end
    wa & wb --> coord
    wa & wb --> reg
    wa & wb --> prox
    cm -.-> coord & wa & wb
```

The Kubernetes resources are designed for specific operational requirements:

| Resource | Implementation rationale |
| --- | --- |
| Coordinator StatefulSet (replicas: 1) | Ensures at most one coordinator process accesses the journal and cache volume claim. Replacements mount the persistent volume after the prior pod terminates. |
| Worker Deployments (one per pool without persistence) | Deploys distinct worker pools to architecture-matched nodes, enabling native execution across `linux/amd64` and `linux/arm64`. |
| Worker `emptyDir` storage, without persistence | Places buildah container storage on node-local ephemeral disks; storage survives worker container restarts to clean up residual attempts, but is discarded with the pod. |
| Worker StatefulSets, with `workers.persistence.enabled` | Gives each worker a volume claim of its own for its container store and tool caches, which survives the pod moving, behind a headless Service; its component label made apart from the Deployment's, so that switching a pool's kind never lets one controller select the other's pods. Pools without persistence stay Deployments, which replace a dead node's pods once they are evicted from it. |
| `workers.toolCaches.enabled` | Passes `--tool-caches`, a switch of its own, since a persistent store is safe for any deployment while persistent tool caches trust every client. |
| Dedicated worker cgroup namespaces | Isolates attempt cgroups from node-level Kubernetes cgroup hierarchies (see below). |

In standard Kubernetes environments, privileged containers share the host node's cgroup namespace.
If multiple worker pods ran directly in the host namespace, they would all share `/sys/fs/cgroup/vamos`,
causing workers on the same node to inadvertently kill each other's child processes during cleanup.
To prevent this, worker containers initialize in an isolated cgroup namespace using `unshare --cgroup --mount`
and mount cgroup2 directly over `/sys/fs/cgroup`,
ensuring the worker process roots its cgroup hierarchy within its own pod boundaries.

Clients resolve the coordinator and registry services using internal Kubernetes DNS names.
CLI commands such as `vamos build` communicate exclusively with the coordinator;
operations like `vamos load`, `vamos save`, and client-side publications connect to the cache registries directly
using the endpoints reported in coordinator capabilities.
