# Design draft: phase 1, mark-and-sweep

Status: draft. The outcome, requirements and decisions this design serves are in
[the roadmap](roadmap.md#phase-1-mark-and-sweep); this document holds how.

## Goals

- Pruning needs no operator: each store keeps itself within a configured budget.
- Eviction runs while builds run, without an exclusive lock, a drain or a refusal.
- What is evicted is what is least worth keeping, and a hot target never loses its cache to a prune.
- Workers manage their own disks without the coordinator or one another.
- `vamos prune --all` keeps today's full wipe for when someone wants it.

Not goals: a shared or replicated store (phase 3), moving blob traffic off the coordinator (phase 2),
or reclaiming the cache registry's bytes, which still needs the registry's own garbage collection.

## Roots

A sweep keeps everything reachable from a root and deletes the rest.
Each root has a stated lifetime, after which what only it reached becomes eligible.

| Root | Reaches | Lifetime |
| --- | --- | --- |
| A `cache.ActionResult` | Its `Output` tree blob and, through the tree, one blob per file; its `Log` blob; its `Image` | Until evicted |
| A tag or pin record | The pulled base image it resolved | Until evicted: it records use and is evicted like a result, at the cost of a pull |
| An upload session | Every blob uploaded under it, or that `Has` or `Missing` answered present under it | Until its lease lapses, or it is handed to the job it submitted |
| An open job, or a finished one still held for delivery | Its graph blob and source trees; every result it has resolved, hit or made; its outcome: each result's image and every `Index` member's, output trees, and an export's manifest and blobs; a push or publication's image or index | Until `Release`, or its retention window ends |
| An attempt, queued in `sched.Sharing`, assigned or live, including one whose job has ended | What its request names, including each step's `Files` tree | Until it reports or its lease ends |
| A publication pin | An image a worker is about to push to the cache registry | Until the attempt reports or its lease ends |
| A stored trace | The trace blob: an attempt's, a job's manifest or a command's | A trace age limit from when it was stored |

Upload sessions, jobs and attempts are the coordinator's roots.
A local build's are in its own process, where no other process's sweep can see them;
local builds are protected by the [horizon](#the-horizon) instead.

Target history references no blobs and keeps its existing 100-day retention.
Tool caches are referenced by nothing; they count toward the budget of the disk they are on,
and are pinned and evicted [locally](#local-tool-caches) and [on workers](#workers) by directory.

Traces form a retention class of their own.
Nothing checks a trace before reusing a result, and the digest a command prints is the only reference to its trace,
so reachability cannot say how long a trace is wanted.
Each stored trace is recorded with its time, and is kept for the trace age limit whether or not anything reaches it;
`vamos trace` on a trace past it reports that the trace is gone.
The coordinator stores attempt traces and job manifests itself, so it knows them,
but a client stores its command's trace with a plain `PutBytes` once the job is done.
Storing a trace therefore becomes an operation of its own, locally and over the remote API,
so that the store records it as a trace.

Marking reads the surviving tree blobs to reach the file blobs.
If that proves slow, a reference list beside each record can replace the reads,
at the cost of keeping list and tree consistent; that is deferred until measured.

An action's key covers its inputs' results, so a hit on a target looks up, and so uses, every ancestor first.
Recency therefore keeps a target's whole chain warm without protecting dependencies explicitly.

## Recording use

- **Records**: a hit on a result, tag or pin record sets its `Used` time,
  written at most once per granularity `G`, as `cache.History` already throttles its own `Used`.
  Locally this can be the record file's modification time.
- **Blobs**: `Put` and `Import` rename over an existing blob, so every write already refreshes it.
- **Any answer that a caller will rely on something existing refreshes it.**
  The refresh lives in the store's primitives, `Has`, `Stat` and `Get` for blobs and `Result` and `Tag` for records,
  so that every caller gets it: `Missing`, `CheckTree`, file deduplication and the scheduler all reach `Has`.
  The cache checker's image checks refresh images the same way.
  Today `fileset.storeFiles` asks `Missing` and skips uploading blobs the store has,
  so without this a sweep between the check and `Submit` would leave the job naming a deleted source file.

Default `G`: one hour.

## The horizon

The horizon bounds which objects a sweep may consider at all.
It differs between the coordinator, which knows its roots, and a local cache directory, which cannot see them.

**On the coordinator**, every job, upload session and attempt is an explicit root,
so the horizon needs only to cover the moments no root does,
such as an attempt's output stored just before it reports:

```text
horizon = min(now − grace, coordinator start + one lease)
```

For one lease after it starts, an attempt of an earlier instance may still be running, as today's prune assumes.
A long build therefore holds back only what it reaches, never what unrelated builds left behind.
Upload sessions renew their lease while the client loads the graph, which can take longer than any fixed grace,
and `Submit` names the session, so that the admitted job takes over its roots.

**In a local cache directory**, each build holds a shared `flock` on a pin file that records its start,
made before its first upload:

```text
horizon = min(now − grace, start of the oldest pinned build)
```

The sweep reads the pins and never takes an exclusive lock, so it neither waits for nor blocks a build.
A pin whose `flock` it can take is stale, from a build that died, and it removes it.
A long local build holds back only objects newer than its start,
which least-recently-used eviction would not choose first;
it delays reclaiming garbage made since, not the sweep as a whole.

In both:

- A record is a candidate only if no root reaches it and its `Used` is before `horizon − G`.
- A blob or image is a candidate only if no root reaches it and it was last refreshed before `horizon`.

Default `grace`: one hour.
With the defaults, nothing used in the last two hours is evicted, even over budget.

The horizon only narrows the candidates.
A candidate can become live again between the sweep choosing it and deleting it,
so the delete itself follows the [deletion protocol](#the-deletion-protocol).

## The deletion protocol

Blobs and records in a `cache.Directory` are deleted in three steps,
which need no lock against builds and hold across every process sharing the directory:

1. **Set aside.**
   The sweep renames the candidate into `trash/`.
   A rename keeps the file's modification time.
2. **Check again.**
   It reads the time again.
   If the candidate was refreshed after the sweep chose it, the sweep restores it.
3. **Delete** the file in `trash/`.

A refresh that finds the file gone looks for it in `trash/` and restores it before answering that it exists.
Every interleaving ends safely:

| Refresh happens | Outcome |
| --- | --- |
| Before step 1 | The refreshed time travels with the file, and step 2 restores it |
| Between steps 1 and 3 | The refresh restores it from `trash/` |
| After step 3 | The refresh finds nothing, answers that it is missing, and the caller uploads or rebuilds |

**Restoring links, never renames.**
A `SetResult`, `Put` or `Import` may have written a new file at the live path meanwhile,
and a rename back would replace a newer result, or a repaired blob, with the old file.
A restore links the file in `trash/` to the live path and then unlinks it from `trash/`;
a link that finds the live path taken leaves the newer file and only unlinks the old one.

A record becomes a candidate only once its `Used` is older than `G`, so a hit on a candidate always refreshes it.

**One sweep at a time.**
Several local builds may each start a background sweep as they finish.
A sweep first takes a non-blocking exclusive `flock` on `sweep.lock`, and gives up if another sweep holds it,
so that two sweeps never set aside, restore or delete the same files.
Builds never take that lock.

A sweep deletes through the `Directory`, so that its running byte counts, which feed the coordinator's metrics,
count what the sweep removes.

On the coordinator, the same protocol applies to its directory,
and publication pins guard the cache registry's tags, below.

## Local tool caches

Several local builds share `tool-caches/`, with no worker process between them, so the rule is the same as for
blobs, by directory:

- A build takes a shared `flock` on a lock file in each `<owner>-<group>-<mapping>-<environment>` directory it mounts,
  held until the attempt ends, and touches the directory's last-use time as it does.
- The sweep takes a non-blocking exclusive `flock` on a candidate directory's lock file, skips the directory if it
  can't, and sets it aside and deletes it as the tool-cache cleanup does today.

## Images

Locally, images in the container store carry creation times,
and the sweep deletes a candidate image through `containers/storage`, whose own locks order it against builds.
An image that a build created after the horizon is never a candidate.
The container store is shared with podman, buildah and other tools,
so the sweep follows the rule `removeCachedImages` in [runner.go](internal/run/runner.go) follows today:
it considers only images named in the cache repository,
and of an image that other tools named too, removes only its cache-repository names.

The cache registry exposes no tag times and has nothing like `trash/`.
A worker pushes a layer image before the attempt reports its result,
so a rebuild of an evicted action can push a tag again while the sweep has it as a candidate.
**Publication pins** close that gap:

- Once a worker has committed an image and knows its ID, it sends a publication pin to the coordinator
  before pushing it.
- Under one coordinator mutex, the sweep marks a tag as being deleted, unless it is pinned,
  and then sends the `DELETE` with the mutex released, clearing the mark when the request ends.
  A pin for a tag being deleted waits for that delete to end before the worker pushes, so the push recreates it.
  A pin for any other tag is recorded at once,
  so a slow registry, which may take up to `registryTimeout` to answer, never stalls other workers' pins.
- A pin recorded first makes the sweep skip the tag.
- A pin lasts until the attempt reports or its lease ends.

The sweep also keeps a table of when it first found each `vamos-cache` tag unreachable,
and deletes a tag only once it has been unreachable for longer than `grace`.
Deleting a tag deletes its manifest, which removes every tag naming that manifest;
in `vamos-cache` each image ID's tag names its own manifest,
so the sweep checks reachability per manifest, which is the same thing.
Deleting a tag frees no bytes until the registry's garbage collection runs; scheduling that stays an operator's task.

## Eviction order

Eviction is cost-aware.
`Provenance.Took` records how long each result took to make,
so a cheap result goes before an expensive one of the same age;
after phase 0, every result has it.
The exact ordering, such as GreedyDual-Size with `Took` as the cost, is for the specification.

Blobs and layers are shared, so the bytes an eviction frees are unknown in advance.
A sweep evicts a batch of records, sweeps, measures and repeats until it is under the low watermark.
A pass that frees nothing ends the sweep, so a limit that cannot be met never evicts everything.

## Budget

Each budget covers storage whose bytes its own deletes free.
Two limits, set independently; crossing either starts a sweep, which stops about 10% below the limit it crossed.

| Option | Limits | Measured by |
| --- | --- | --- |
| `--cache-max-size <bytes>` | The bytes of the stores the budget covers | A walk of the directory and the container store's sizes |
| `--cache-min-free <bytes or %>` | Free space on the filesystem holding the cache | `statfs` |

A sweep measures afresh rather than trusting the running counts in [size.go](internal/cache/size.go),
which see only the changes made through their own handle and miss other processes' writes.

The default is `--cache-min-free=10%` and no size limit,
so pruning works with no configuration and Vamos never decides how large a cache should be.

| Where | Covers | How it is set |
| --- | --- | --- |
| Local builds | The cache directory, its tool caches and the container store | `$VAMOS_CACHE_MAX_SIZE` and `$VAMOS_CACHE_MIN_FREE`, following the [flag conventions](docs/user/reference/cli/flags.md) |
| Coordinator | Its cache directory | Its own flags, and Helm values |
| `vamos coordinator --local` | Its cache directory, its tool caches and the container store | Its own flags |
| Workers | Their container store and tool caches | Their own flags, and Helm values per pool; for a pool without persistence, the chart derives a default size limit from the `emptyDir` `sizeLimit` |
| Cache registry | No byte budget: the coordinator's sweep deletes unreachable tags, and the registry's garbage collection reclaims bytes | |

`vamos coordinator --local` serves remote clients from `run.Local` behind `remote.Server`,
with the local container store and export jobs.
Its sweep is the coordinator's, with explicit roots from its jobs and upload sessions,
and it also honours local pin files, since a standalone build may share its cache directory.

## When sweeps run

- **Locally**, at the end of a build, when a limit is crossed, in the background, as `git gc --auto` does.
- **On the coordinator**, on a periodic loop and when a job ends.
- **On workers**, on their existing cleanup loop.

## Workers

Nothing on a worker's disk is referenced from outside that worker:

| What | Where the real copy is | Cost of deleting it |
| --- | --- | --- |
| Base images in its container store | The pull-through proxy | A pull |
| Built layer images | The cache registry, which an attempt pushes to before reporting | A pull |
| Tool caches | Nowhere; nothing references them by design | A slower build with the same output |

So each worker sweeps alone, from local information only, and no worker's eviction can make a result wrong elsewhere.

- **Pins** live in the worker process's memory, behind one mutex.
  Attempts run in subprocesses, but the worker process starts each one,
  as it already chooses each attempt's tool-cache root and pins its epoch.
  Before starting an attempt it pins the image IDs and tool-cache directories its request names.
- **Images an attempt makes** are never candidates while it runs:
  the sweep skips any image created after the oldest live attempt started.
  `containers/storage` orders the sweep's deletes against the subprocesses' pulls and commits.
- **Crashed attempts** are covered by the existing rule that cleanup pauses
  while an earlier run's cgroups hold processes.
- **Use** is recorded in memory and saved periodically to one JSON file:
  the last use of each image ID and of each `<workspace>/<label>/<owner>-<group>-<mapping>-<environment>`
  tool-cache directory.
  Losing it in a crash makes the order worse, never a delete unsafe,
  and a worker without it seeds it from image creation times and directory modification times.
- **Eviction** is least recently used first, of images and of whole tool-cache directories, under one budget.
  `Took` does not apply: losing an image costs a pull.
- **A worker never deletes** from the cache registry and never talks to another worker.
- **Pools without persistence** need a size limit below their `emptyDir` `sizeLimit`
  ([values.yaml](remote/helm/vamos/values.yaml)), or Kubernetes evicts the pod first.
  `--cache-min-free` cannot stand in for it:
  `statfs` on an `emptyDir` reports the node's filesystem, not the volume's limit.
  The chart therefore derives a default `--cache-max-size` from `sizeLimit` when persistence is off.

An embedded database on workers was considered and rejected.
The hard part is keeping a pin consistent with whether the image or directory still exists,
and neither can join a database transaction, so pin before use and delete only unpinned would still be needed.
Pins need not survive a restart, and use times can be rebuilt, so durability buys nothing.
Locally, a database that one process opens, such as Badger or bbolt, would serialize concurrent builds,
and one that many processes share, such as SQLite, would still leave blobs and images outside its transactions.

## Cache epochs and `prune --all`

Today every prune advances the coordinator's [cache epoch](docs/developer/remote-execution.md#cache-epochs),
which sets aside every worker's tool caches.
Routine eviction no longer does so.
Only `vamos prune --all` advances the epoch,
to drop every tool cache across a fleet, for example a poisoned one.
A worker sent no epoch, by a coordinator that cannot read it, keeps its current caches.

`vamos prune --all` keeps today's full wipe, its generation fencing locally and remotely,
and its refusal while builds run.
Plain `vamos prune` runs a sweep now, down to the low watermark.
The remote prune request gains a body naming which of the two it asks for.

## Failure and partial progress

- A sweep deletes records before the blobs and images they reached,
  so a sweep that stops partway leaves only unreachable objects, which the next sweep finds.
- A sweep that stops between setting a file aside and deleting it leaves it in `trash/`,
  where a refresh can still restore it and the next sweep finishes it.
- A tag deletion that fails leaves an orphan tag, which causes no collision, as today.
- Deletion never follows symlinks or crosses mount points, as the tool-cache cleanup already ensures.

## Metrics

Bytes and objects per store, bytes reclaimed per sweep, sweep duration,
restores from `trash/`, the age of the horizon, time over budget, and the cache hit rate.
These are also the measurements that decide what phases 2 and 3 should prioritise.

## Order of work

1. Refresh in `Has`, `Stat`, `Get`, `Result`, `Tag` and image checks; record `Used` on hits.
2. The deletion protocol, with restores by link, `sweep.lock`, and tests for every interleaving in its table.
3. Trace records, and storing a trace as an operation of its own, locally and remotely.
4. The local sweep: pins, horizon, mark, tag and pin record eviction, cost-aware eviction,
   local tool caches, budget options, the background trigger.
5. The coordinator sweep: upload sessions, roots from jobs, `sched.Sharing` and live attempts,
   publication pins with per-tag deletes, the cache registry's table of unreachable tags, and `coordinator --local`.
6. The worker sweep: in-memory pins, the use file, image and tool-cache eviction,
   Helm values with a default size limit from `emptyDir`.
7. `vamos prune` and `vamos prune --all`, cache epochs only on `--all`, documentation.

## Questions for the specification

- The exact eviction ordering, and the cost given to tag and pin records, whose loss costs a pull.
- The trace age limit, and whether traces under it can be evicted early when a store is over budget.
- Whether a local pin has a maximum age, so that a hung build cannot hold the local horizon back forever.
- How long an upload session's lease lasts and how often the client renews it.
