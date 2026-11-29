# Design

## Context

See [proposal.md](proposal.md) for motivation and [the spec delta](specs/tool-caches/spec.md) for the behavior.

The pieces this design builds on:

- A worker runs each assignment in a subprocess, `vamos attempt`,
  which reads an `run.AttemptInput` from its standard input
  and builds a `localRunner` of its own (`internal/run/attempt.go`).
  That runner leaves `toolCacheRoot` empty,
  so `openToolCaches` takes the temporary branch and every cache is given empty, whatever the request says.
- A standalone executor sets `toolCacheRoot` to `<cacheDir>/tool-caches`,
  where `cacheDir` is `vamos/` beside the store's graph root (`run/runner.go:41`).
  On a worker that is `/var/lib/containers/vamos`, under the same mount as its container store.
  The persistent branch checks the workspace name, reads `Request.CacheEnvironments`,
  and publishes each cache's directory atomically with `publishDir`,
  so attempts racing in separate processes are already safe.
- The coordinator runs the scheduler, so `Request.CacheEnvironments` is already filled there, but it is `json:"-"`,
  so it never reaches the worker.
  `Request.Workspace` and `NoToolCaches` already travel,
  but the coordinator sets `sched.Options.NoToolCaches` to true for every build (`coord/coordinator.go:781`),
  whatever the client asked.
- The coordinator's cache generation is one more than the record store's count of prunes,
  so it survives restarts and starts at 1.
  A replaced record store starts at 1 again, so the generation alone does not tell two stores apart.
  The pool already records the generation each attempt started in (`coord/pool.go`), but `Assignment` does not carry it.
- A coordinator prune is an exclusive job, refused while any attempt is live or waiting for a worker,
  and for a lease after the coordinator starts, so when it runs no attempt of an earlier generation is running,
  apart from one a partitioned worker has not yet fenced, and none is assigned after it.
  A coordinator that restarts fences the earlier instance's attempts.
- A worker asks for assignments in one loop per registration (`Worker.work`), and starts each in a goroutine of its own;
  the next registration's loop starts only once the last one has returned.
- A standalone prune renames `tool-caches/` aside under the build cache's exclusive lock
  and deletes it afterwards (`setToolCachesAside`,
  `deleteToolCacheTrash`).
  Workers hold no such lock: their attempts use the coordinator's content store, not a local `cache.Directory`.
- Registration checks only that the worker's `ActionVersion` is the coordinator's,
  so a worker and a coordinator of different releases can pair, as `WorkerInfo.Publishes` already allows for.
- The chart runs each worker pool as a Deployment whose `/var/lib/containers` is an emptyDir.
  The coordinator is already a StatefulSet with an optional volume claim template, through `vamos.pvcSpec`.

## Goals / Non-Goals

**Goals:**

- A worker started with `--tool-caches` behaves as a standalone executor does for each attempt,
  with the same layout and keeping apart,
  and a prune on the coordinator reaches it without the coordinator knowing which workers exist.
- A pool whose workers differ in the switch, or in release, builds every request the same way,
  only faster on some workers.
- A default chart install keeps a worker pool's controller and failover as they are today.

**Non-Goals:**

- Telling the client, or the build's statuses, which worker gave a warm cache.
  Provenance already records whether a cache was given empty.
- Clearing a worker's container store on a prune, or bounding the size of either.
- Any change to a standalone executor's cache layout or prune.

## Decisions

### The coordinator passes `--no-tool-caches` on

`Coordinator.run` sets `sched.Options.NoToolCaches` from `req.NoToolCaches`, rather than to true,
and its comment says why: a worker without `--tool-caches` gives every cache empty anyway,
and one with it honors the client's clean build.
`vamos coordinator --local` is unchanged: its executor still asks for empty caches itself.

### A cache epoch: a random ID made for each generation

In this design, an epoch is always a cache epoch, unrelated to `sched.Request.Epoch`,
the time a target stamps its files with.

`cache.RecordStore` gains `CacheEpoch(ctx) (generation uint64, epoch string, err error)`,
which returns the store's current generation, its own count of prunes,
which the coordinator turns into its advertised generation by adding one, as it does today,
together with its cache epoch,
a random 128-bit ID in 32 lowercase hex digits made for that generation the first time it is asked,
so that a caller never pairs an epoch with a generation it was not made for.
An unreadable generation is returned as that error alone, which the pool treats as today,
failing the attempt so the generation still fences its result;
when the generation is confirmed but no epoch can be found or made,
it returns the generation with an error wrapping `cache.ErrNoCacheEpoch`, and the pool sends the assignment,
fenced by that generation, without an epoch.
The memory store keeps it in memory.
The `Directory` keeps it in a directory named for its generation, beside the generation's own file,
holding one file with the ID, and makes it in these steps:

1. Read the generation; if it can't be read, return that error.
   If the epoch directory for that generation exists, read its ID and go to step 4,
   unless the ID is missing or not 32 lowercase hex digits, as a crash can leave it;
   then go to step 4 with it marked damaged, leaving the directory as it is,
   since a newer creator removing this generation's files looks the same.
   If step 4 confirms the generation and reading the ID did not fail with `ENOENT`, return `cache.ErrNoCacheEpoch`,
   so that this generation's attempts get empty caches until the next prune makes a new one;
   the coordinator logs the damaged directory once per generation,
   and the reference says how to clear it without losing results: stop the coordinator, remove that directory,
   and start it again.
   Replacing it instead would let two handles that both found it damaged each publish an ID,
   and workers would get two epochs for one generation.
2. Otherwise write a new ID into a temporary directory whose name carries the generation,
   flush the file and the temporary directory to disk, rename that directory to the epoch directory's name,
   and flush the record directory that holds it before any caller returns the ID,
   as `internal/run`'s unexported `publishDir` publishes a cache's directory,
   with a helper of the same shape in `internal/cache`, which does not import `run`.
   A rename onto a directory that already holds a file fails, so a handle that got there first keeps its ID,
   which every handle then reads;
   all agree, none ever reads a partial write, and no filesystem support beyond rename is needed.
3. Remove the temporary directory, on every path.
4. Read the generation again, whether the epoch was found or made.
   If it moved, start over from step 1 rather than fail,
   as a creator paused across a prune must when a newer creator has removed its directories.
   If it did not move and a step failed with `ENOENT`, try again from step 1 a few times,
   then give up with `cache.ErrNoCacheEpoch`, so that nothing loops a caller forever;
   a cancelled context ends it at once.
5. Once the generation is confirmed, and the first time a handle flushes the record directory for the epoch,
   whichever handle made it, so that a failed flush or a handle that recreated an earlier generation's directory
   before it saw the prune leaves nothing behind for long,
   remove the epoch directories and temporary directories of earlier generations, which nothing reads again,
   a crash's leftovers included, and never a current generation's, which another handle may be about to rename;
   a removal that fails is logged and left for a later call, and the call still returns the epoch;
   a temporary directory that a crash left in the current generation stays until the next prune moves the generation on.

Any other error, such as a brief `ENOSPC`, is returned wrapping `cache.ErrNoCacheEpoch`, and the next call tries again.
The flushes make an epoch survive a crash once any caller has returned it;
a host that loses power before then loses only an ID no worker has seen, and if it leaves a damaged one,
that generation's caches stay empty until the next prune or the remedy above.
With no epoch, an assignment carries none, and that attempt's caches are empty;
only an unreadable generation fails an attempt.
`ClearResults` is unchanged, and a prune never asks for an epoch,
so neither a standalone prune nor a coordinator's gains a failure path, and a prune on a full disk still frees it.
Only the coordinator asks for an epoch, for attempts of open jobs, which a prune never runs beside,
and for registrations, outside the pool's lock,
where a registration that races a prune may carry the epoch from just before it,
which the worker's next assignment corrects.
That epoch is never older than one the worker already holds from the same store: the worker can hold a newer one only
from an assignment made after that prune,
which ended before the registration's read began.

Binding the epoch to the generation, rather than renewing it in `ClearResults`, means any prune makes a new epoch,
including one by a coordinator from before this change during a rollback, and a replaced store makes its own.
A store restored from a snapshot names the epoch it had then, and brings back that time's results;
a worker that still holds that epoch's caches keeps them, as they belong with those results,
though they may hold writes made after the snapshot, and one that has moved on sets them aside.
A prune after the restore makes a new epoch.
A restore replaces the whole record directory while the coordinator is stopped, as the reference says;
one that left later generations' files beside the restored ones could bring back a later epoch at the next prune,
and is not supported.

`remote.Assignment` gains `CacheEpoch`,
filled by the pool with the epoch `CacheEpoch` returns beside the generation when the attempt is made,
for every attempt, a push or publication's too.
The generation stays the coordinator's fence for results; the epoch only names workers' caches.
Since every assignment carries it, a worker learns of a prune from whatever it is given next.
A coordinator that can't read the epoch sends none, so the attempt's caches are empty and the build goes on.

The pool encodes each assignment's body right after `pick` has taken the attempt off the queue and started its lease,
as the assignment's trace comes from the span `pick` starts, but outside `p.mu`,
so a large encode never holds up other workers' polls and heartbeats,
and the handler sends exactly the bytes it checked.
The attempt is the worker's while it encodes, but its lease can't expire then, and starts as the body is sent;
an attempt that ends, or whose builds or poll leave, meanwhile is settled then, unsent.
`remote.Workers.NextAssignment` returns that body as bytes, which the pool encodes with a `json.Encoder`,
so it ends with the newline `writeJSON` adds today,
and the handler sets the JSON content type and writes the bytes as they are.
The body the worker reads is the JSON and that newline, so an assignment fits when the length of those bytes,
newline included, is at most `MaxJSONBody`.
If one that fits without the request's `CacheEnvironments` would not fit with it,
the pool encodes a shallow copy of the assignment and its request without the map, never changing `at.req`,
which the scheduler and retries share.
The epoch stays, so the worker still learns of a prune,
but a request that mounts caches and names no environments gets empty caches,
which the temporary branch gives without environments.
If the assignment still does not fit, the pool drops the epoch too, so that one that fits today, from either release,
is never refused for this change.
An assignment that would not fit even without both is one no worker, of either release, can decode,
so the pool fails its attempt with an error that says so, rather than sending it to each worker in turn.

`remote.Registration` carries the current epoch too, read before `pool.Register` takes `p.mu`,
so a slow disk never holds up other workers, and left out when the read fails, so registration never fails for it.
A worker learns of a prune when it registers, even if the pool sends it no work.
Restarting a particular worker is how an operator makes it set its old caches aside
when it would otherwise wait for an assignment,
as a full worker that a healthy peer's builds pass by can;
the reference says so.

### A worker's caches live under `worker-tool-caches/<graph root digest>/<epoch>/`

A worker started with `--tool-caches` keeps its caches at
`<cacheDir>/worker-tool-caches/<root>/<epoch>/<digest(workspace)>/<digest(label)>/<owner>-<group>-<mapping>-<env>/data`,
where `<root>` is the digest of the worker's graph root, made absolute, cleaned and with its symbolic links resolved,
so that a restart that spells it differently finds the same caches.
The worker resolves its graph root in `Worker.Run`, before its first registration, creating it with mode 0700,
as the store would, if it is missing, as a fresh volume has none until the store is first opened;
if that fails, it logs why and runs without keeping caches.
It derives both `cacheDir` and the digest from the resolved path,
so that an alias under another parent finds the same directory too.
Below the epoch, the layout is the standalone one,
made by the same `persistentToolCache` when an attempt first mounts a cache, so keeping apart by workspace, label,
owner, group, ID mappings and environment needs no new code there;
the one change to `persistentToolCache`, below, serves standalone builds too.

`cacheDir` is the resolved graph root's parent's `vamos/`, so two workers whose graph roots share a parent share it;
the graph root's digest keeps each worker's caches, and what it sets aside, its own,
even when the two serve different coordinators.
A worker whose graph root moves leaves its old root's caches behind; the reference says to delete them by hand.

A separate root, rather than a level inside `tool-caches/`,
keeps a worker and a standalone build that share one container store, as on a single machine that runs both,
out of each other's way: a standalone prune renames `tool-caches/` aside and never sees the worker's caches,
and a worker never sets aside a standalone build's.

*Alternative*: `tool-caches/g<N>/...`.
Rejected: a standalone prune would take the worker's caches with it,
and a standalone build's `countToolCaches` would count generation directories as workspaces.

### The worker orders epochs in its assignment loop and cleans up in a loop of its own

In a worker started with `--tool-caches`, `Worker.work` chooses each request's cache directory before it calls `start`,
in memory, doing no filesystem work there that could hold an assignment past its lease.
Assignments are chosen one at a time, in the order the coordinator made them,
and a registration's are all chosen before the next registration's.
Every valid epoch an assignment or a registration carries, a push's and one whose environments were dropped included,
becomes the worker's current epoch and wakes the cleanup loop, the registration's before the worker's first poll,
which is what sets the others aside;
only an attempt given persistent caches pins it.
It gives:

- **Empty caches** for a request that mounts caches but carries no environments, as the size fallback sends,
  for an assignment without an epoch, as from a coordinator from before this change or one that couldn't read its epoch,
  for an epoch that is not 32 lowercase hex digits, and for an epoch the cleanup loop has reserved,
  which still becomes the worker's current epoch, so that cleanup reserves it no more once released.
- **Otherwise** the epoch's directory, which becomes the worker's current epoch.
  The runner creates the directory when an attempt first mounts a cache, so a mountless attempt makes nothing.

The worker passes its choice to the subprocess as `AttemptInput.ToolCacheRoot`, the path, empty for empty caches,
so the path is derived once.

A cleanup loop, one goroutine that `Worker.Run` starts with its own context,
so after `worker.New` has made its containment, does all the filesystem work, and stops when `Run` returns,
starting no rename after;
trash it leaves undeleted the next start removes.
It first deletes its own root's trash, `<root>.trash-*`, which a kill during a delete left, never a sibling worker's.
Then, each time the current epoch changes, each time an attempt of another epoch ends,
and again on a timer while anything is left to do, it lists its root and, for each entry other than the current epoch,
reserves it under the worker's mutex, checking again that it is neither current nor pinned,
renames it to a `<root>.trash-<random>` directory beside it outside the mutex, and releases it;
trash is deleted outside the store's locks, as `deleteToolCacheTrash` does.
An entry it can't rename, as a full disk can cause, it deletes in place, still reserved;
a failed delete keeps the reservation,
and is retried on the timer whether or not the epoch is still listed as not current, until a retry finishes it.
While an epoch is reserved, the assignment loop gives its assignments empty caches,
so no attempt ever runs in a tree being moved or deleted;
once it is released, the epoch's next attempt makes a fresh tree.
Setting aside creates nothing, so on a full disk it still runs;
until the space is freed, attempts that write fail, as the risks below say.
Listing again each time, rather than remembering what was set aside, keeps the rule the same across a worker's restarts;
until the worker's first registration or assignment that carries a valid epoch it knows no current epoch,
and sets nothing but trash aside, and until the cgroups that an earlier run of the worker left,
which `cleanLeftovers` kills, are empty, it sets nothing aside at all,
since their processes may still have caches mounted, and nothing records which epochs they used.
Every attempt cgroup, whether or not its attempt pinned an epoch, stays in the worker's record until it is gone.
Once its attempt has ended, and its goroutine has handed the cgroup to the cleanup loop, so that nothing will create,
enter or use it again, the timer kills what is left in it again and removes its empty cgroups from the bottom up,
as it does for earlier runs' leftovers, so none is left behind for lack of a pin.
Leftovers are the attempt cgroups that this run did not make: the worker records each cgroup's name under its mutex
before it creates the cgroup,
keeps the record until the cgroup is gone, a failed creation included,
and compares a listing against it under the same mutex, so a rescan never counts the current run's attempts,
even one being made.
A failure to list the worker's cgroups counts as leftovers it cannot see,
and also blocks setting aside until a listing on the timer succeeds, logging while it does.
The cleanup loop keeps the IDs of those leftovers, checks them on its timer, kills them again,
and logs while any still blocks it,
so a process that never dies is reported rather than leaving the volume to fill in silence.

Any epoch other than the current one is set aside, because each prune makes a new epoch,
and the coordinator never assigns an attempt of an earlier epoch after one of a later,
nor does a registration carry one older than the worker holds, as the epoch section says.
Choosing in the loop, rather than in each attempt's goroutine,
is what makes that hold on the worker: a goroutine delayed past a later assignment has already been chosen.

No cache is moved or deleted while an attempt that mounts it runs, as a standalone prune promises.
Each attempt given persistent caches whose request mounts some pins its epoch,
taken in `Worker.work` under the worker's mutex in the same step that chooses the epoch,
so that no attempt waits unpinned,
and held apart from the record of running attempts: the pin stays until the attempt's subprocess has exited
and its cgroup subtree is unpopulated,
as its `cgroup.events` says, or, when no subprocess was started or the cgroup is already gone,
as when making the cgroup failed or a lost lease ended the attempt before it ran, until the attempt's goroutine ends,
so an attempt whose kill left processes behind, which today only logs and drops its record, keeps its pin,
and the cleanup loop's timer keeps running while any pin waits on a cgroup, writing the kill again each time,
removing the subtree's empty cgroups from the bottom up, and releasing the pin once the subtree is unpopulated and gone.
The cleanup loop skips every pinned epoch, and comes back when a pin is released.
An attempt that mounts nothing, or gets empty caches, pins nothing.
An attempt of another epoch still running is one whose result the coordinator will refuse,
as a prune is refused
while any attempt is live and a restarted coordinator does not know an earlier instance's attempts,
so waiting for it costs only space.
The first attempt of the new epoch, and any racing it, `publishDir` a fresh tree.
`persistentToolCache` treats a cache's directory that lacks its `data` directory,
as an in-place delete stopped by a kill leaves it,
as incomplete: it makes `data` in a temporary directory beside it and renames it into place with `renameat2`
and `RENAME_NOREPLACE`,
used only on this repair path,
so that a cache's first creation keeps today's rename and needs no filesystem support for the flag;
if the repair fails with anything but `EEXIST`, such as `EINVAL` or `ENOSYS` where the flag or the call is refused,
`openToolCaches` gives that mount a temporary directory, recorded as given empty with no environment,
rather than failing the attempt,
since a plain rename would silently replace an empty `data` another attempt has already opened;
the loser gets `EEXIST` and uses the one in place;
every path removes its temporary directory, and a refused repair is logged with its errno,
and never removes the cache's directory, so two attempts that both find `data` missing end with one,
and a restore that brings back such an epoch never mounts a missing path.
A label's directory left without its `label` file is used as it is,
as that file only names the label for people reading the directory.

Each worker is the only user of its container store, as the chart and the development environment run them;
the graph root's digest keeps workers on separate stores apart, not two workers on one store.

*Alternative*: the coordinator tells every worker to clear its caches when a prune runs.
Rejected: a worker that is down, or not yet registered, misses the message,
and the coordinator would need to know which workers keep caches.
The epoch reaches each worker with its next assignment, whenever that is.

*Alternative*: workers learn the epoch at registration.
Rejected alone: a prune happens while workers stay registered.
The assignment is the one place every attempt passes through.

### The attempt subprocess keeps caches only for a valid workspace

`run.Attempt` sets the runner's `toolCacheRoot` to `AttemptInput.ToolCacheRoot`
when it is set and the request's `Workspace` passes `graph.CheckWorkspaceName`.
Otherwise it leaves it empty, and `openToolCaches` gives every cache empty, as today.
`NoToolCaches` already selects the temporary branch.
`openToolCaches` changes only by the per-mount fallback for a failed repair, below;
so its strict checks hold on a worker: a request that mounts caches with no environment for a label fails the attempt.

A request with no valid workspace name gets empty caches rather than a failure,
because the coordinator does not check names and does not know
which workers keep caches: failing would make one request's outcome depend on which worker of a pool it landed on.
The local executor's refusal stays, since there the request has one executor.

### Mixed releases give empty caches

A new worker paired with an older coordinator gets no epoch, and an older coordinator asks for empty caches anyway;
an older worker ignores the new fields and gives every cache empty.
Neither fails a build: an assignment that the environments, or the epoch,
would push over the size limit is sent without them, and one too large without both was too large before this change,
so registration needs no new check.

### A clean build can join a warm attempt

`sched.Sharing` joins a running attempt by its action's key, which leaves out `NoToolCaches`,
so a build under `--no-tool-caches` that joins another job's attempt gets that attempt's result,
made with the workspace's cache, as a standalone build's does today.
Provenance already records the attempt that made the result, so the joining build can see it.
Giving such a request an attempt of its own would split sharing by a flag that changes no key;
this change keeps the standalone behavior and the reference says so.

### `Request.CacheEnvironments` is encoded

Its tag becomes `json:"cache_environments,omitempty"`.
The key is the digest of `Action` alone, so this changes no key.
The earlier design kept it in process only because no worker needed it,
and noted that two jobs naming different environments for one key share an attempt,
which uses whichever environment started it.
That holds on a worker too.

### The coordinator's prune report drops the tool-cache count

A coordinator removes no tool caches itself, and cannot count what its workers will drop.
The coordinator branch of the CLI's prune report no longer names tool caches,
rather than printing a count that is always 0.
`api.Pruned.ToolCaches` is unchanged, and still only a standalone executor fills it.
The reference says that workers' caches hold nothing written before the prune from their next attempt after it.

### The chart: a Deployment, or a StatefulSet with persistence

`workers.yaml` renders each pool as today's Deployment while `workers.persistence.enabled` is false.
When it is true, it renders a StatefulSet instead, with a headless Service per pool for its `serviceName`,
`podManagementPolicy: Parallel`, so that scaling up starts every new worker at once,
the default `RollingUpdate` strategy, the pool's existing pod template,
and a volume claim template named `containers` for `/var/lib/containers`, through `vamos.pvcSpec`,
as the coordinator's does.
The pod template then mounts the claim where it mounted the `containerStore` emptyDir, which it no longer declares;
`containerStore`'s `sizeLimit` and `medium` then no longer apply, which the values file says, so the two never meet.

- `workers.persistence` has `enabled`, default false, so an upgrade asks for no storage and changes no controller;
  `size`, `storageClass` and `accessModes`;
  and `retention` as `persistentVolumeClaimRetentionPolicy`, which Kubernetes enables by default from 1.27 and,
  from 1.23, behind a feature gate, as the values file says;
  a cluster without it ignores the field and keeps every claim.
  The default is Kubernetes's own, Retain for both, so a scale-down keeps warm volumes for the next scale-up.
- `workers.toolCaches.enabled`, default false, adds `--tool-caches` to the worker's arguments.
  It is allowed without persistence: an emptyDir still keeps caches across restarts of the container.
- Both merge per pool, as every other worker value does, so a pool can turn either on alone.

Kubernetes keeps a StatefulSet's `volumeClaimTemplates` fixed, so a persistent pool's size,
storage class or access modes can't change in place.
`values.yaml` and the reference say how: delete the StatefulSet with `--cascade=orphan` and upgrade,
which leaves existing claims as they were;
grow an existing claim in place where its storage class allows expansion;
and otherwise replace a claim by deleting it without waiting, `kubectl delete pvc --wait=false`,
since its protection keeps it while its pod uses it, and then the pod,
so that the StatefulSet makes both again at the new spec.
A retained claim keeps its spec when persistence is turned off and on again.
Turning persistence on
or off changes the pool's kind: `helm upgrade` creates the new controller before it deletes the old one,
so for a while both run their pods, which is harmless, as each worker registers on its own and has a volume of its own.
The values file says how to avoid the overlap.
Turning persistence off deletes the StatefulSet, so its claims survive only while `retention.whenDeleted` is `Retain`,
and scaling it to zero first also needs `retention.whenScaled` to be `Retain`;
both are by default, and `Delete` on either loses the warm volumes the next switch on would find.
Turning persistence on scales down a Deployment, which has no claims, so it needs neither.

The StatefulSet and its headless Service take a name made from the Deployment's, `<fullname>-<component>`,
of at most 52 characters,
since a StatefulSet's revision labels add eleven characters to its name and a label value is at most 63.
The component's part, `worker-<pool>`, is made a DNS label of at most 30 characters: lowercased,
with every character other than a letter, digit or hyphen, such as a dot in a pool's name, made a hyphen,
leading and trailing hyphens dropped, and cut to 30; when any of that changes it, its end is replaced by a short hash
of the original.
Where the whole is still longer than 52, the release's part is cut short and a hash of the whole put before the
component's, so that the pool can still be told apart.
The StatefulSet's pod template labels and selector give the persistent pool a component label value of its own,
`<component>-persistent`, made a DNS label likewise but of at most 63 characters, as a label value is,
so that while both controllers run during a switch, neither selector matches the other's pods.
Since a pool or a pull-through cache could be named to produce that value too,
the chart fails to render if a persistent pool's component label equals any other component label it makes,
across Deployments, StatefulSets and registries.
It checks only collisions that involve a persistent pool, so a release that renders today,
even one whose labels already collide, still upgrades while persistence stays off.
A pool without persistence keeps today's labels, since a Deployment's selector can't change.
The chart fails to render if two resources of one kind among the Services and StatefulSets it makes,
the registries' included, end with one name, which a persistent pool's Service and StatefulSet, of different kinds,
may share, as a pool named like another's made name, or a pull-through cache named like a worker pool, could.

A StatefulSet does not replace a pod on a node that stops answering until the node is removed
or the pod is force-deleted,
and rolls an update out one pod at a time;
a pod of a bad release that never becomes ready stops that rollout, and if rolling back leaves it stuck,
it must be deleted by hand, as Kubernetes's forced rollback describes, which the values file says.
Removing a resource that collides with a persistent pool's label, and adding the pool, belong in separate upgrades,
since Helm creates new resources before it deletes old ones, and deletes them in the background;
the values file says that too, for both directions,
and for a persistent pool whose Service and StatefulSet names an outgoing registry used,
and says to wait until the outgoing resources and their pods are gone before the second upgrade.
The values file says to force-delete a worker's pod, or remove its node,
only once the old worker is known to have stopped or lost the volume, as Kubernetes advises,
since a replacement started beside a live worker on one volume would break the rule that each worker has its store to
itself.
Keeping the Deployment for pools without persistence limits both to the pools that asked for volumes,
which a ReadWriteOnce claim would hold to the dead node anyway.

The values file says that the volume must be a block-backed filesystem that the overlay driver supports, not NFS,
that nothing bounds the caches' size, how a full volume is recovered, and what `toolCaches.enabled` trusts.

*Alternative*: a StatefulSet for every pool, whatever the persistence setting.
Rejected: every default install would lose a dead node's workers until someone stepped in,
and switching persistence can't happen in place either way.

### The development environment and tests

`remote/compose.yaml` starts its workers with `--tool-caches`,
so the environment developers use exercises the warm path.
Its anonymous volumes already keep the store across restarts.

The scenarios run in `internal/features`.
The steps need a worker started with arguments of its own,
since `GivenACoordinatorWithAWorker`'s arguments go to the coordinator;
a worker stopped and started again on the same stores, for the prune scenario;
and the existing step that sends a graph request without a workspace name,
aimed at the coordinator and extended to capture the step's output.
Each probe's observation checks that its step ran rather than being replayed from a cached result.
The epoch rules are also covered by a Go test of the worker, without buildah.

A manual check of reuse must run distinct actions, since a repeated build is served from the cache without an attempt,
and must read a marker the first wrote, since provenance records a cache created for the attempt as not given empty,
as it does a warm one.
It uses a pool of one worker, so both actions land on it.

## Risks / Trade-offs

- [Any client can write to any workspace's caches on a caching worker,
  and what it writes can reach shared results] → Off by default, on only by an operator's flag;
  the reference and the values file say what it trusts.
  Authentication is a later change for the whole protocol.
- [A worker's volume fills: every attempt it runs that writes fails] → Documented sizing.
  Reclaiming starts with the worker's first assignment or registration after the prune that carries an epoch;
  the reference says to restart a worker that gets no work, so that it registers again.
  A coordinator prune frees the caches' share once the worker's next assignment has made the new epoch current
  and the cleanup loop has set the old caches aside and deleted them,
  or deleted them in place when a rename failed, so attempts can still fail until then;
  images are not pruned, so a volume full of them needs its claim grown, where its storage class allows expansion,
  or replaced.
  The coordinator retries an attempt elsewhere only when the worker is lost, so the failure reaches the build.
  Eviction is a later change.
- [N workers warm N copies, so most attempts in a large pool start cold] → Accepted for now;
  affinity can steer attempts later without a spec change, since which worker an attempt lands on was never specified.
- [A persistent worker on a dead node: the StatefulSet, and its ReadWriteOnce volume,
  hold the pod until the node is removed or the pod is force-deleted] → Leases move its attempts;
  the pool runs with one worker fewer until then.
  Pools without persistence stay Deployments.
- [A replaced record store wipes warm caches] → Correct: its results are gone,
  so rebuilding them cold costs nothing extra.
- [A warm cache's provenance records its environment, adding about 75 bytes per mount,
  so a result near the record store's 1 MiB limit can now exceed it
  and miss on every lookup] → Standalone builds have recorded environments this way since the change before this one;
  the limit is a later change for both.
- [A damaged epoch, which only a crash before its flush completes can leave,
  keeps every caching worker cold for its generation] → The coordinator logs it,
  and the reference gives a remedy that keeps results.
- [A trash delete that keeps failing keeps its space] → The cleanup loop retries it on a timer and logs each failure.
- [A worker killed while deleting an epoch in place, after any failed rename, a full disk being one cause,
  leaves part of that tree, perhaps a `data` whose index names files already gone,
  and a restore of the record store to that epoch would give attempts what is left] → It needs a full disk,
  a kill and a restore together;
  such a cache can fail a build that trusts its index.
  The reference says to delete that epoch's directory on the worker while it is stopped,
  before starting it against a record store restored to that epoch.
- [Deleting a large set-aside tree takes disk I/O while attempts run] → It runs in the background,
  outside the store's locks, as a standalone prune's does.

## Migration Plan

`helm upgrade` changes no worker controller until an operator sets `workers.persistence.enabled` for a pool,
which replaces its Deployment with a StatefulSet;
its workers restart once, and their attempts move to other workers or retry as on any worker loss.
Setting `workers.toolCaches.enabled` only adds the flag.
A worker and coordinator of different releases give empty caches, so they can be upgraded in either order.
To roll back, upgrade to the previous chart; volume claims left behind are deleted with the namespace or by hand.
A rolled-back worker ignores `worker-tool-caches/`, which the volume keeps until it is deleted.
