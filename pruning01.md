# Automating cache pruning

Someone has to run `vamos prune` by hand, or action results, content blobs, cached layer images and tool caches keep growing until the disk fills up.
Two properties of today’s prune make automating it hard.
It **wipes everything at once**: it keeps tag records, pulled base images and target history used in the last 100 days, and deletes every other cached result,
so every automated prune leaves every target with an empty cache.
It also **refuses rather than waits**: a local prune needs the exclusive `flock` without waiting,
and a coordinator refuses to prune while any job is open or any attempt may still be running.
A plain timer would mostly fail on a busy system, and when it succeeded, the next builds would run with an empty cache.
[Pruning and local locking](docs/developer/storage.md#pruning-and-local-locking) ·
[Generation-fenced pruning](docs/developer/remote-execution.md#generation-fenced-pruning) ·
[`invocation.prune`](internal/cli/cli.go)

## Run today’s prune at better times

| Option | What it buys | Tradeoff |
| --- | --- | --- |
| **Prune when Vamos’s own changes empty the cache anyway** | Record the `sched.ActionVersion` and Vamos version the cache was written under. When either changes, every old action key is already unreachable, so a prune removes nothing a build could still use. | It covers only upgrades. |
| **`prune --wait`** | Retry until no build holds the lock, or the coordinator has no open job, up to a timeout. A scheduler can call it without failing whenever a build is running. | Under steady load it may never find a gap, so on a coordinator it needs the next option. |
| **Pause new builds on the coordinator** | A scheduled or requested prune stops accepting new submissions, waits for open jobs to finish, prunes, then accepts them again. Held submissions wait instead of being refused. | Builds see added latency. Generation fencing already keeps the prune correct, so this changes only the wait. |
| **Prune after a build when over budget** | After a local build releases its shared lock, check the cache’s disk usage. If it exceeds a budget, try the exclusive lock without waiting and prune, as `git gc --auto` does. If another build holds the lock, skip. | It still empties the whole cache, just less often and only when needed. |
| **Helm CronJob and a disk alert** | A CronJob runs `vamos prune --wait` against the coordinator, and a metric and alert watch the cache volume. | It’s the least work, but it is still the same full wipe on a timer. |

## Change what a prune deletes

| Option | What it buys | Tradeoff |
| --- | --- | --- |
| **Two-generation cache** | Keep a current and a previous generation. A lookup checks current first, then previous. A hit in previous is copied or hard-linked into current. A prune deletes only the previous generation, and current becomes previous. Anything used since the last prune survives. It reuses the existing generation counter and fencing, and a prune is still one bulk delete. | Promoting a result means following its blobs and layer images. Lookups that miss in current check a second place. |
| **LRU or age-based mark-and-sweep** | Record when each action result was last used, as target history already records `Used` at least weekly. Delete results unused for N days, then sweep the blobs and layer images no surviving result references. Optionally keep deleting until the cache fits a size budget, like BuildKit’s `keepStorage`. | Needs a list of the blobs and layers each result references. It also needs a sweep that runs while builds hold the shared lock, for example by deleting only blobs written before the mark began. This is the largest change. |
| **Prune each store on its own** | Worker tool caches already age out by cache epoch. Layer images and content blobs could get their own rules too. | Each store’s rules get simpler, but there are more independent parts to keep consistent. |

## Let other tools expire data

Registry retention policies, such as ECR lifecycle rules or Harbor retention, could expire the cache repository’s tags.
Object-store lifecycle rules could expire content blobs, if blobs move to a shared store
as [Coordinator scalability](scaling02.md) proposes.
These tools delete outside generation fencing.
The cache already handles some missing content: unusable task results run again and corrupt logs count as a miss.
But corrupt globs fail the build (`TestCache_ResultsThatCantBeUsedAreBuiltAgain`),
so every lookup would have to treat missing content as a cache miss before this is safe.

## Recommendation

**Start with pruning on a version change, `prune --wait`, pausing new builds on the coordinator, and a Helm CronJob.**
They are small, and they reuse the existing locks and generation fencing.
**Then build the two-generation cache.**
It fixes the reason nobody wants to prune, losing the whole cache, without tracking each result’s references.
Build mark-and-sweep only if users need a strict disk budget rather than “unused since the last prune”.

The measurement that would change this recommendation is **the cache hit rate in the builds after a prune**,
alongside the cache volume’s growth rate.
If hit rates recover within a build or two, a scheduled full prune is cheap enough, so stop after the first step.
If they stay low for long, build the two-generation cache.
If the cache outgrows its disk between scheduled prunes, a size budget, and with it mark-and-sweep, becomes necessary.
