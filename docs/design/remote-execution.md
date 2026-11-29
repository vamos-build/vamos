---
title: "Remote execution"
description: "Coordinator and workers, how remote execution extends the local model, HTTP transport, leases, worker tool caches, crash recovery and Kubernetes."
---

This document describes how Vamos scales beyond a single machine by replacing the in-process local executor with a
remote coordinator and a pool of worker nodes.
It builds directly on the core single-machine model described in the earlier design pages, collecting every
distributed mechanism and every behavioral difference from local execution in one place.
Instructions for launching the local development environment are in the
[contributor guide](../../.agents/kb/remote-environment.md).

## Plugging into the architecture

Remote execution leaves the client/executor contract and scheduling engine unchanged.
When started with `--coordinator`, `cli` swaps `run.Local` for `remote.Client`, an HTTP implementation of
`api.Executor` and `cache.ContentStore`.
On the server side, `coord.Coordinator` runs the same `sched.Scheduler` engine as the local executor, substituting
a worker pool (`coord.pool`) as `sched.Runner` and a registry-backed `coord.checker` as `sched.Checker`.

```mermaid
flowchart LR
    cli["cli"] -- "--coordinator" --> rclient["remote.Client<br/>HTTP stub"]

    subgraph coordinator["vamos coordinator"]
        server["remote.Server"]
        coord["coord.Coordinator<br/>api.Executor"]
        csched["sched"]
        pool["coord.pool<br/>sched.Runner"]
    end

    subgraph workers["vamos worker × N"]
        worker["worker.Worker"]
        attempt["run.Attempt<br/>subprocess"]
    end

    rclient -- "HTTP" --> server
    server --> coord --> csched --> pool
    pool -- "assignments over HTTP" --> worker
    worker --> attempt
```

## Distributed topology

A remote deployment consists of a coordinator, one or more workers, a shared cache registry for built layers,
and one or more pull-through caching proxies for upstream base images:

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

| Component | Architecture role |
| --- | --- |
| Coordinator | The `vamos coordinator` service, combining [coord](../../internal/coord/doc.go) and [remote](../../internal/remote/doc.go). Schedules graphs across workers, owns the shared content and record stores, and validates cache hits against the cache registry. Never mounts container storage or executes actions directly. |
| Worker | The `vamos worker` daemon from [worker](../../internal/worker/doc.go). Executes assigned attempts in isolated subprocesses, pushes built layers to the cache registry, pulls bases through the pull-through proxy, and runs destination pushes and publications. |
| Cache registry | A standard CNCF Distribution OCI registry holding built layers tagged as `<repository>:<image ID>`, with tag deletion enabled for pruning. |
| Pull-through cache | A read-only caching proxy mirroring upstream registries (such as Docker Hub) to avoid upstream rate limits; upstream credentials live on the proxy. |

Registries require no proprietary extensions.
The coordinator never contacts external destination registries: pushes and publications run on workers using worker
credentials, while the coordinator contacts only the shared cache registry (to verify cache hits and delete tags on
prune).
The coordinator advertises registry access mappings in `api.Capabilities.Registries`, using `registries.conf`
prefix patterns so clients know where to read completed images.
Commands that resolve upstream tags directly, such as `vamos update` and pin recording, contact upstream registries
rather than pull-through proxies.

Authentication is not yet implemented; every HTTP handler routes through `remote.Server.Middleware`, where future
authentication will attach.
Deploy coordinators and registries strictly inside trusted private networks.

## How remote execution differs from local

Most core mechanics (target graphs, action keys, target history, attempt sharing, two-phase publications) work the
same way remotely as locally.
The subsections below collect every way remote execution extends or differs from the single-machine model.

### Image locations and delivery

In a local build, built images live in the single local container store and reach the client through an export job
into the content store.
In a remote build, images move through registries instead:

```mermaid
flowchart LR
    result["ActionResult<br/>Image: sha256:config…"] --> l1["the container store's name,<br/>locally"]
    result --> l2["a pulled base's registry<br/>reference by digest"]
    result --> l3["…at the pull-through cache, where<br/>the coordinator maps its registry to one"]
    result --> l4["a layer built on a worker:<br/>cache repository tagged by image ID"]
```

- **Publishing built layers**: A worker pushes every built layer to the shared cache registry under
  `<cache-repository>:<image ID>` before reporting completion.
  When another worker needs an input image that is not in its local container store, it pulls from the registry
  locations recorded in `ActionResult.Locations`.
- **Cache checking**: The coordinator's `Checker` validates built-layer hits against the cache registry.
  For resolved pulls, it checks only that an image ID and platform are recorded, without querying upstream
  registries—workers fetch missing base layers on demand through the pull-through cache proxy.
- **Client delivery (`finish`)**: A coordinator never runs export jobs into the content store.
  For `load`, `save`, or `--push-from=client`, the client finish phase reads images directly from the registry
  locations reported in `api.Result` (assembling indexes from their members' locations).
  Finish matches intermediate image prefixes against `api.Capabilities.Registries`: if a policy marks an intermediate
  registry insecure, finish enables `DockerInsecureSkipTLSVerify` (allowing plain HTTP or untrusted TLS) for reading
  source artifacts while still applying `--tls-verify` to final destinations.
- **Secrets**: Plaintext secret values are never serialized over the network, so passing `--secret` is refused when
  using `--coordinator`.

### Platforms and emulation

A coordinator can serve multiple worker architectures at once, advertising every platform configured with `--offer`
or served by a registered worker in `api.Capabilities.Platforms`.

**Choosing the execution platform.** Before loading begins, the client picks one graph-wide `EXEC_PLATFORM` from the
platforms the coordinator offers.
Coordinators should configure `--default-exec-platform` so clients connecting from different host architectures pick
the same `EXEC_PLATFORM` and share action keys for architecture-independent tasks:

```mermaid
flowchart TD
    start(["choose execution platform"]) --> flag{"--exec-platform?"}
    flag -- "given" --> offered1{"coordinator<br/>offers it?"}
    offered1 -- "yes" --> use1["use it"]
    offered1 -- "no" --> refuse1["refused, listing<br/>those offered"]
    flag -- "no" --> def{"--default-exec-platform<br/>set and offered?"}
    def -- "yes" --> use2["use it"]
    def -- "no" --> host{"coordinator offers<br/>client's host platform?"}
    host -- "yes" --> use3["use client's host platform"]
    host -- "no" --> count{"how many<br/>offered?"}
    count -- "one" --> only["use it"]
    count -- "none" --> refuse2["refused: nothing<br/>to run commands on"]
    count -- "several" --> refuse3["refused: choose one<br/>with --exec-platform"]
```

**Routing each action to a worker pool.** After loading completes, `Scheduler.runPlatform` sets
`sched.Request.RunPlatform` (outside the action key) to pick which worker pool handles each action.
Command-running actions for an offered platform run natively on workers of that platform;
command-free actions (such as `add()`-only layers) prefer a worker of their `RunPlatform` for layer locality,
falling back to any registered worker if none is available.
Emulated actions require explicit client opt-in via `--emulate` (`sched.Options.OptIn` / `api.GraphRequest.Emulate`):

```mermaid
flowchart TD
    action(["action for target platform P"])
    action --> native{"Coordinator offers P natively?<br/>(Options.Native, Options.Offered)"}
    native -- "yes" --> onP["RunPlatform = P<br/>(prefers a worker of P)"]
    native -- "no" --> onExec["RunPlatform = EXEC_PLATFORM<br/>(prefers an exec-platform worker)"]
    onP --> cmdsP{"Runs commands?"}
    onExec --> cmds{"Runs commands?"}
    cmdsP -- "no" --> any["runs on a preferred worker,<br/>or any worker if none is registered"]
    cmds -- "no" --> any
    cmdsP -- "yes" --> runP["runs natively on a worker of P"]
    cmds -- "yes" --> emu["must run emulated on<br/>an exec-platform worker"]
    emu --> permit{"--emulate given?"}
    permit -- "yes" --> runemu["runs emulated, provenance records emulation"]
    permit -- "no" --> refuse["target refused before running"]
```

Workers inspect `/proc/sys/fs/binfmt_misc` at startup solely to report which foreign architectures their host kernel
can emulate when registering with the coordinator.

### Scheduling, demand, and pruning

- **Parallel dispatch**: Unlike the local executor (`Bound = 1`), a coordinator configures a higher `sched.Options.Bound`
  to keep its worker pool busy, sending `sched.Request` and receiving `sched.Report` as JSON over HTTP.
- **Demand grace period and sweeping**: Coordinators configure a demand grace period and run a periodic `Jobs.Sweep`
  loop that withdraws unwatched builds after the grace period and evicts finished jobs after their retention window.
  While an attempt waits in the worker pool queue, the pool polls `sched.Demanded` and `sched.Permitted` on each
  heartbeat interval, cancelling queued work if all attached jobs disconnected or if emulation is no longer permitted
  by any attached job.

### Generation-fenced pruning

Local pruning excludes concurrent builds with a host kernel `flock`
(see [Storage and identity](storage.md#pruning-and-local-locking)).
Because a coordinator cannot hold file locks across remote clients, it coordinates pruning using
**generation fencing**:

- `RecordStore.Generation` holds a monotonically increasing counter incremented on every prune.
- The coordinator advertises `Generation() + 1` in `api.Capabilities` (0 disables generation checks).
- Clients read the generation before capturing sources and include it in `Submit`.

```mermaid
sequenceDiagram
    participant C as Client
    participant Co as Coordinator
    participant Cs as Content store
    participant Rs as Record store
    participant Reg as Cache registry

    C->>Co: Capabilities
    Co-->>C: Generation g
    C->>Cs: capture sources
    C->>Co: Submit(graph, Generation g)
    Note over Co: checked once admitted,<br/>when no prune can start

    Note over Co: Prune, refused while any job is open<br/>or any attempt may be live
    Co->>Cs: ClearContent
    Co->>Rs: ClearResults, generation advances
    Co->>Reg: delete every tag of the cache repository
    C->>Co: Submit(graph, Generation g)
    Co-->>C: refused: run the command again
```

Pruning refuses to run while any job is open or attempts from ended jobs may still be settling (`api.ErrSettling`),
and executes in strict order:

1. **Clear content blobs before records**: Clearing records advances the generation counter, so any client admitted
   under the new generation uploads sources into a content store that is no longer being wiped.
2. **Delete cache registry tags last**: If tag deletion fails partway through, leftover tags are unreferenced orphans
   that cause no cache collisions.
3. **Preserve pulls and proxies**: Tag records, target history within retention, and pull-through caches stay intact.

Any worker report arriving for an attempt started under an earlier generation is rejected.

## HTTP transport and connection recovery

The [remote](../../internal/remote/doc.go) package implements HTTP clients and servers for both the client/coordinator
API and the coordinator/worker API:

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

Wire formats follow strict rules:

- Protocol metadata encodes as JSON matching `api` and `sched` structures.
- Content blobs stream as raw HTTP bodies, verified by sha256 on both upload and download so transport corruption is
  distinguished from missing objects.
- Sentinel errors serialize as structured error codes so `errors.Is` works identically on remote clients.

### Recovering from dropped connections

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

- Every `Submit` and `Prune` carries a client-generated UUID and the coordinator's instance ID.
  Retrying after a lost acknowledgement returns the existing job handle without duplicating work; a different
  coordinator instance rejects the retry to avoid ambiguous state.
- Idempotent operations (`Cancel`, `Release`, `Result`) operate on a `JobID` and automatically retry transport errors.
- Blob downloads resume from byte offsets after connection drops.

## Workers and attempt execution

Workers register their platform, runtime version, slot capacity, and supported emulators, then long-poll
`NextAssignment` over HTTP.
Each assigned attempt executes in a dedicated subprocess of the `vamos` binary inside its own cgroup,
ensuring cleanup terminates every background child process a build command may have spawned.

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
            W->>Co: Heartbeat
            Co-->>W: renewed, or kill
        end
        P->>Reg: push built layer by image ID
        P-->>W: report line, last
        W->>W: wait for exit, remove container
        W->>Co: Report
        Co->>Co: Sharing records the result
    end
```

- A worker spawns the attempt subprocess only after its initial lease renewal succeeds, compensating for dispatch
  latency.
- Subprocess output and spans flow through bounded in-memory buffers so a slow coordinator applies backpressure
  rather than exhausting worker memory.
  Live HTTP event delivery is best-effort: failed batches are logged and dropped rather than requeued.
  For how worker spans are shifted onto the coordinator's clock and exported, see
  [Observability](observability.md#clock-alignment).

### Assignment

The coordinator schedules pending attempts across workers using two fairness rules:

1. Builds with the fewest currently running attempts go first.
2. Within a build, older queued actions go before newer ones.

Platform matching enforces native execution:

- A build treats a platform as native if it was offered when the build was submitted (via `--offer` or a registered
  worker) or when the build reaches that target.
  Command-running actions for a native platform run only on workers of that platform, waiting if none is currently
  registered.
- Command-running actions for non-native platforms run on the build's execution platform on a worker advertising an
  emulator for the target architecture.
- Actions that run no commands (such as add-only layers) prefer the same platform as above, but may run on any
  available worker while none of the preferred platform is registered.
- Once a platform is native for a build, the coordinator records it in the build's journal before dispatching work
  so a coordinator restart will not silently fall back to emulation.
  This write is best-effort: on failure, the coordinator logs it and runs natively anyway, and the next successful
  journal write carries the platform (a crash before that write lands may emulate or refuse remaining work).

If all workers for a required platform disconnect, the build pauses, emits a diagnostic waiting event, and waits
until a matching worker registers or the client cancels the build.

### Leases and monotonic fencing

Terminating a subprocess does not guarantee immediate exit—a process in uninterruptible disk sleep can outlive a
signal and its lease.
The coordinator therefore enforces **monotonic fencing**: any report arriving after a lease expires is permanently
rejected.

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

- **Cooperative fencing**: The worker tracks lease expiry on its local monotonic clock, fencing the attempt at a
  conservative fraction of the lease measured from when the heartbeat was *sent*.
  Because the coordinator renews upon receipt, the worker sends termination signals before the coordinator's lease
  can expire.
- **Explicit kills and timeouts**: Heartbeat timeouts fall under the monotonic fence; an explicit `kill` or `stale`
  heartbeat response kills the attempt immediately.
- **Cgroup cleanup**: Cleanup waits a bounded interval for processes to exit before removing the cgroup;
  if a process stays stuck in uninterruptible sleep, cleanup logs a warning and yields, and workers sweep residual
  cgroups on startup.
- **Retry policy**: Build actions and publication Phase 1 digest uploads lost to dead workers are retried elsewhere up
  to a bounded retry limit.
  Final image pushes and publication Phase 2 tag writes are never reassigned to another worker after worker loss,
  because external registry mutations may already have succeeded (transient HTTP errors within a live attempt are
  still retried).

## Tool caches on workers and cache epochs

A worker started with `--tool-caches` keeps persistent [tool caches](storage.md#tool-caches) beside its container
store under a dedicated root:

```text
worker-tool-caches/<sha256 of resolved graph root>/<cache epoch>/
```

Below `<cache epoch>/`, the layout matches the standalone `tool-caches/` layout.
Resolving and cleaning the graph root ensures restarts spelling the path differently reuse the same caches,
and using a separate root keeps a worker and a standalone build sharing a container store out of each other's way so
neither prunes the other's caches.
A worker without `--tool-caches` (and `vamos coordinator --local`) passes no cache root to its runner, giving every
attempt an empty temporary directory inside its container directory and recording it as given empty in provenance.

**Cache epochs.** A cache epoch ties worker tool caches to the coordinator's record store so coordinator prunes
invalidate worker caches without the coordinator tracking which workers exist:

- `RecordStore.CacheEpoch` returns the store's generation paired with a random 128-bit ID generated on first use and
  stored in `epoch-<generation>/id` via flushed atomic rename.
  Every prune advances the generation and creates a new epoch, as does replacing the store.
  A damaged epoch directory (from a crash before flush) yields `cache.ErrNoCacheEpoch` until the next prune
  (or until removed while the coordinator is stopped).
- The coordinator includes the epoch on every registration and assignment it can, along with `--no-tool-caches`,
  workspace name, and `CacheEnvironments`.
  An epoch is omitted if unreadable, if a newer generation was observed since queueing, or if an assignment approaching
  `remote.MaxJSONBody` must drop `CacheEnvironments` first and then the epoch to fit.
- Because a worker polls one assignment at a time and adopts each valid epoch in assignment order before polling
  again, it never receives an epoch older than its current one.
- An attempt receives empty caches when its request omits environments, lacks a valid unreserved epoch, or has an
  invalid workspace name.
  Attempts given persistent caches pin their epoch until their subprocess and every child cgroup have exited.
- When paired across an upgrade with a pre-epoch coordinator or worker, every cache is given empty (matching the
  older release's behavior), so coordinator and workers can upgrade in either order.

**Cleanup and container removal.** A background worker cleanup loop sets aside every unpinned epoch other than the
current one by renaming it to `<root>.trash-*` (falling back to reserved in-place deletion if rename fails) and
deletes trash outside container-store locks.
Deletion never follows symlinks or crosses mount points (using `openat2` or `statx` mount IDs, logging and skipping
directories if seccomp blocks both) and pauses while cgroups left by a prior worker run still hold processes or
cannot be listed.

For temporary empty caches inside an attempt's container directory, the runner deletes `tool-caches/` itself before
removing the container while the lease is still renewed, avoiding holding container-store locks during `DeleteContainer`.
After an attempt exits—and on worker startup for crashed attempts—`run.RemoveAttempt` likewise removes the container
directory's `tool-caches/` outside store locks first, then deletes the container (treating an already-gone layer as
unmounted so partial removals finish on retry).
Deleting an unusually large temporary cache left behind by a crashed subprocess with a pending report can outlast
the lease, causing the coordinator to count the attempt lost and retry it; this tradeoff is accepted because normal
attempts clean up their own temporary caches before exiting.

## Coordinator crash resilience

When configured with `Config.State`, the coordinator persists active build state to a disk journal (`instance` plus
`jobs/<id>.json`), writing each record via temp file, `sync`, and atomic rename under an exclusive `lock` file so at
most one coordinator process owns the directory.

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

Crash recovery enforces these invariants:

- Every admitted job is synced to disk before `Submit` responds to the client.
- Interrupted push, publication, or prune jobs fail immediately on recovery because partial external mutations cannot
  be safely resumed.
- Intermediate journal updates during a build are best-effort: disk failures are logged while execution continues in
  memory, and recovery resumes from the last synced checkpoint.
- Critical recovery writes (restart counters, finalized outcomes) must succeed; startup halts if they fail to sync.
- Resumed event streams start past the highest pre-restart event index, delivering a restart `gap` event to
  reconnecting watchers.

For coordinator OpenTelemetry trace export (including how resumed jobs continue in the same trace) and Prometheus/OTLP
metrics, see [Observability](observability.md).

## Kubernetes deployment

The Helm chart in [remote/helm/vamos](../../remote/helm/vamos/values.yaml) deploys the remote topology to Kubernetes:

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

| Resource | Rationale |
| --- | --- |
| Coordinator StatefulSet (`replicas: 1`) | Ensures at most one coordinator mounts the journal and cache volume claim at a time; a replacement mounts only after the prior pod terminates. |
| Worker Deployments (without persistence) | Schedules distinct pools onto architecture-matched nodes (`linux/amd64`, `linux/arm64`) and replaces pods automatically if a node dies. |
| Worker `emptyDir` storage (without persistence) | Keeps buildah container storage on node-local ephemeral disk; survives container restarts for residual cleanup, discarded with the pod. |
| Worker StatefulSets (`workers.persistence.enabled`) | Gives each worker a dedicated volume claim for its container store and tool caches behind a headless Service, using a distinct component label so switching pool kinds never overlaps selectors. |
| `workers.toolCaches.enabled` | Enables `--tool-caches` independently of persistence because persistent container storage is safe for any cluster whereas persistent tool caches trust every client. |
| Dedicated worker cgroup namespaces | Isolates attempt cgroups from the host node hierarchy so workers sharing a node cannot kill each other's subprocesses. |

In Kubernetes, privileged containers ordinarily share the node's cgroup namespace, which would make co-located workers
share `/sys/fs/cgroup/vamos` and inadvertently terminate one another's attempts during cleanup.
Worker containers therefore initialize inside a private cgroup namespace via `unshare --cgroup --mount` and mount
cgroup2 over `/sys/fs/cgroup`, rooting their cgroup hierarchy inside each pod.

Clients reach the coordinator and registries via internal Kubernetes DNS names: `vamos build` talks only to the
coordinator, while `load`, `save`, and `--push-from=client` also contact the registries advertised in
`api.Capabilities.Registries`.
