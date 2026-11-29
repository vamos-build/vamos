# Proposal

## Why

Tool caches make a standalone build incremental, but a coordinator's workers give every cache empty,
so a remote build compiles everything every time: the root `BUILD`'s Go tasks rebuild the standard library
and every module on each run.
Workers also keep their container store on an emptyDir that a pod move loses,
so a rescheduled worker pulls every base again.
The archived `tool-caches` change left this door open on purpose: an executor may give any cache empty,
and a warm cache changes no key, so workers can keep caches without a BUILD file or key changing.

## What Changes

- `vamos worker` takes `--tool-caches`, off by default.
  A worker started with it keeps each workspace's caches in its build cache directory, beside its container store,
  and gives each attempt the cache that earlier attempts on the same worker left, kept apart by workspace, label, owner,
  group, ID mappings and environment image as a standalone build's is.
  Without the flag a worker gives every cache empty, as today.
  Caches are per worker: attempts on other workers of the pool never see them,
  and the coordinator does not steer attempts towards warm workers.
- Turning `--tool-caches` on is a statement of trust: every client of the coordinator names its own workspace,
  and nothing authenticates it, so any client can write to any workspace's caches on those workers,
  and what a step reads from them may reach a result that every workspace reuses.
  The reference says so; nothing enforces it.
- The coordinator passes the client's `--no-tool-caches` on to workers.
  Today it asks every worker for empty caches, whatever the client said.
- The scheduler's environment image for each mounted cache now travels to workers with the request,
  as it does to a standalone runner.
- Each assignment carries the coordinator's cache epoch,
  a random ID its record store makes for each generation and keeps with its records, so that every prune,
  by any release, makes a new one.
  A worker keeps its caches under the epoch, so the first attempt after a coordinator prune,
  or after the record store is replaced, starts every cache empty;
  the worker takes epochs in the order it receives assignments,
  and a cleanup loop of its own sets aside the caches of every other epoch and deletes them.
  A prune leaves workers' container stores alone.
- The Helm chart keeps each worker pool a Deployment, with its store on an emptyDir,
  unless `workers.persistence.enabled`,
  which makes the pool a StatefulSet that gives each worker a volume claim of its own for `/var/lib/containers`,
  holding its container store and its tool caches across the pod moving.
  `workers.toolCaches.enabled` passes `--tool-caches`.
  The two are separate switches: a persistent store is safe for any deployment, since images are content-addressed,
  while persistent tool caches carry the trust above.
- Nothing bounds how large a worker's caches grow: the chart documents sizing the volume.
  A full volume fails that worker's attempts that write to it until a coordinator prune's set-aside caches are deleted,
  or, if images fill it, until an operator grows the worker's claim, where its storage class allows expansion,
  or replaces it.
  Eviction is a later change, for standalone builds and workers alike.
- Turning persistence on or off replaces that pool's controller, so its workers restart once.
  Kubernetes keeps a StatefulSet's claim templates fixed, so a new size,
  storage class or access modes reach existing claims only by growing them, where the storage class allows,
  or replacing them, as the values file says.
  A chart upgrade that changes neither leaves the pool's kind alone.
- A worker or coordinator from before this change, paired with one after it, gives every cache empty,
  as both do today: an assignment without an epoch never keeps caches, and no build fails for the mix.
  An assignment that the caches' environments would push over the worker's size limit is sent without them,
  with empty caches, and without the epoch too if that is still not enough;
  one too large even then fails its attempt in the pool, rather than going to each worker in turn.

Out of scope: `vamos coordinator --local` still gives every cache empty;
a standalone build's cache layout and prune are unchanged;
worker affinity, a stable worker name, shared or snapshotted caches across workers, and cache size limits.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `tool-caches`: a worker started with `--tool-caches` keeps each workspace's caches,
  kept apart as a standalone build's are, and one without it gives every cache empty;
  after a coordinator prune, a worker's caches hold nothing written before it;
  a worker's persistent cache is recorded in provenance with its environment, as a standalone build's is.

## Impact

- `internal/cli`: `vamos worker --tool-caches`.
- `internal/cache`: a record store has a cache epoch, made for each generation and kept with its records.
- `internal/worker`: chooses each attempt's cache directory from its flag, its graph root and the assignment's epoch,
  in its assignment loop, and sets aside and deletes the caches of other epochs in a cleanup loop.
- `internal/remote`: `Assignment` and `Registration` gain the cache epoch,
  and `Workers.NextAssignment` returns the body the pool encoded, which the handler sends as it is.
- `internal/coord`: passes the client's `NoToolCaches` on, and the pool puts each attempt's epoch on its assignment.
- `internal/sched`: `Request.CacheEnvironments` is encoded, so it reaches workers.
- `internal/run`: `AttemptInput` carries the cache directory the worker chose;
  an attempt's runner keeps persistent caches there when the request's workspace name is valid;
  `persistentToolCache` remakes a cache's missing `data` without removing its directory, for standalone builds too.
- `remote/helm/vamos`: a worker pool with persistence becomes a StatefulSet with volume claims,
  and every pool gains a tool-cache switch;
  `values.yaml`, `NOTES.txt` and the chart's tests.
- `remote/compose.yaml`: workers run with `--tool-caches`, so the development environment exercises it.
- Docs: `docs/user/reference/build/tool-cache.md`, `docs/user/reference/cli/worker.md`, `docs/user/reference/remote.md`,
  `docs/user/reference/cache.md`, `docs/user/reference/cli/prune.md`, `docs/design/remote-execution.md`,
  `docs/design/storage.md`, `.agents/kb/remote-environment.md`, `.agents/kb/smoke-checks.md`, `internal/run/doc.go`,
  `internal/worker/doc.go`, `internal/sched/doc.go`, `internal/cache/doc.go`.
- Tests: the scenario "A remote build gives every cache empty" keeps a worker without the flag;
  new scenarios for a warm worker and for a coordinator prune; Go tests of the worker's epochs.
