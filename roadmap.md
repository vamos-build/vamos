# Roadmap: automatic pruning and a scalable coordinator

Two problems share one cause.
Pruning is manual and wipes the whole cache,
and the coordinator is a bottleneck and a single point of failure.
Both rest on the assumption that one process owns all state
and that there are moments when nothing is running:
a local prune needs an exclusive `flock`,
and a coordinator prune needs no open job and no live attempt
([Pruning and local locking](docs/developer/storage.md#pruning-and-local-locking),
[Generation-fenced pruning](docs/developer/remote-execution.md#generation-fenced-pruning)).
An automated prune on a busy system rarely finds such a moment, and when it does, every target loses its cache.
More coordinators, or a standby, would make such moments rarer still.

So the first real step is to make pruning incremental and safe while builds run.
That alone automates pruning, and it removes the global quiet moment that would otherwise block every later step.

| Phase | Work | Design |
| --- | --- | --- |
| 0 | Remove the code that lets different releases interoperate or reads what an older release stored | [Draft](design-phase0.md) |
| 1 | Least-recently-used eviction with mark-and-sweep, on clients, the coordinator and workers | [Draft](design-phase1.md) |
| 2 | Clients and workers read and write the content store directly, not through the coordinator | After phase 1 ships |
| 3 | A state store interface for records, the job journal and submission IDs | After phase 1 ships |

This roadmap says what each phase delivers, what it must keep safe, what it unlocks and what it depends on,
and records the decisions already made, so that a design does not reopen them.
How each phase works belongs in its design.

## Phase 0: remove compatibility paths

**Outcome.**
Code that exists only so that different releases interoperate, or that reads what an older release stored, is gone.
In its place, the coordinator states which worker and client versions it accepts, and refuses the rest.

**Safety requirement.**
After the upgrade, nothing an older release wrote is read as if a current one wrote it:
no journal record, cached result or tag record.

**Unlocks.**
Phase 1 changes the stores, the worker protocol and their tests without carrying these paths through each of them.

**Depends on.**
One coordinated upgrade: clients, the coordinator and workers deployed together, a drained coordinator,
and a full prune.

**Decided.**

- **Explicit version ranges, not implicit compatibility.**
  Workers state a worker protocol version and clients a client API version, alongside `graph.Version`,
  and the coordinator accepts a range of each.
  After phase 0 every range holds one version; a later change may widen one when it needs a mixed deployment.
  This is a one-time cleanup, not a rule against compatibility.
- **The compiler finds compatibility code.**
  Each version has a named constant, and compatibility code branches on it,
  so raising a minimum deletes the constant and every path that served it fails to compile.
- **A client too old to know about ranges is refused too**, by a version header on every request.
- **Stored data from older releases is not read**: `sched.ActionVersion` is raised,
  and `vamos.lock` no longer keeps fields it does not know.

## Phase 1: mark-and-sweep

**Outcome.**
Cache space is reclaimed automatically while builds run, hot results are kept where possible,
and `vamos prune --all` remains for a full reset.

**Safety requirement.**
Every artifact stays from its upload through its delivery, including across retries and coordinator restarts.
Anything a caller was told exists stays until whatever relies on it has finished.

**Unlocks.**
With no global quiet moment needed for routine pruning,
a standby or several coordinators need no prune barrier (phase 3).
The handoff of an upload to the job that submits it is the one phase 2's direct uploads need.

**Depends on.**
Phase 0.
Within the phase, local eviction and worker eviction depend on nothing else and can ship independently.
Coordinator eviction needs the upload handoff and protection for images being pushed to the cache registry.

**Decided.**

- **Least-recently-used mark-and-sweep, not rolling cache generations.**
  It keeps each result by its own use, can meet a byte budget, and needs no copying of results between generations.
- **Cost-aware eviction**: of two results equally old, the one that took less time to make goes first.
- **Budgets are configuration**, as a size limit, free space, or both.
  By default only a free-space floor applies, so pruning works with no configuration.
- **Workers manage their own disks**, independently of the coordinator and of one another:
  nothing on a worker's disk is referenced from anywhere else.
- **No embedded database**, on workers or locally:
  the objects being protected cannot join its transactions, so it would not remove the need for pins.
- **`vamos prune --all` keeps today's full wipe**, and is the only thing that drops every worker's tool caches.
- **The cache registry's bytes stay with the registry's own garbage collection**;
  Vamos deletes only tags nothing reaches.

## Phase 2: direct access to the content store

**Outcome.**
Clients upload and workers fetch blobs directly, from an S3-compatible store or the cache registry,
and the coordinator hands out locations instead of carrying bytes.
That removes the coordinator's bandwidth bottleneck and shrinks its state to small records.

**Depends on.**
Phase 1's handoff of an upload to the job that submits it,
so that cleaning up an upload no job references needs nothing new.

**To decide in the design:**
the backend, since the cache registry keeps only blobs a manifest references;
how a direct read or upload records use of a blob;
and how deletion stays safe in a store without the filesystem's atomic rename.

## Phase 3: a state store interface

**Outcome.**
Records, the job journal, submission IDs and what protects artifacts from eviction move behind one interface,
with today's disk as the first implementation.
A replicated store, and then an active/passive coordinator, become a matter of a new implementation.

**Depends on.**
Phase 1, so that one sweeper elected with the leader can read every root from the store, with no barrier.

**To decide in the design:**
the store, such as Postgres or an embedded replicated log;
how the coordinator's instance ID becomes a cluster ID with a leader term;
and fencing for failover, which needs its own design,
since `prune --all` and the protection of images being pushed still need one coordinator to decide.

## Independent of the phases, when measurements call for it

- **Cheaper dispatch**: running counts per build, and pending work indexed by worker compatibility.
  It can start whenever assignment latency rises while compatible worker slots sit idle.
- **Active/passive failover**, and workers re-adopting running attempts after a failover, after phase 3.
- **Sharding coordinators by workspace**, after phase 3.
