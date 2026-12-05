# Automating cache and image pruning

Right now, `vamos prune` is **all-or-nothing and exclusive**—it wipes all action results, content blobs, cached layer images, and tool caches, and refuses to run while any build is active ([`internal/cache/directory.go`](internal/cache/directory.go#L109-L117), [`internal/coord/coordinator.go`](internal/coord/coordinator.go#L867-L905)). In remote mode, it also leaves two storage pools behind: **cache registry blobs** (which aren't freed until `registry garbage-collect` runs; [`remote/helm/vamos/templates/registries.yaml`](remote/helm/vamos/templates/registries.yaml)) and **persistent worker container stores** ([`remote/helm/vamos/values.yaml`](remote/helm/vamos/values.yaml)).

Automating pruning breaks down into three levels of sophistication: automating *when* full prune runs, replacing full prune with *incremental GC*, and closing the *worker/registry* gaps.

## 1. Automate the existing full `prune` (lowest effort)

Works with today's generation-fenced and `flock`-based semantics, but still causes a periodic "cold cache cliff."

- **External schedule (Helm `CronJob` / systemd timer / cron)**
  - Run `vamos prune` off-peak with retry/backoff when refused as busy.
  - In Kubernetes, pair it with a registry GC step (e.g., switch the Distribution registry to read-only or pause admission, run `registry garbage-collect --delete-untagged`, resume).
- **Coordinator "drain & prune" (idle-window or maintenance trigger)**
  - Today `Coordinator.Prune` fails immediately if any job is open. Adding a **drain mode** (stop admitting new builds, wait for in-flight jobs to finish, prune, resume) or an **idle trigger** (auto-prune when idle for *N* minutes *and* disk usage or age exceeds a threshold) avoids failing on busy clusters.
- **Opportunistic local prune**
  - At the end of a local `vamos` command, if the cache directory exceeds a configured size/age threshold, attempt a non-blocking exclusive `flock` upgrade on `cache.Directory` and prune (or spawn a short-lived background helper) only if no other local build is active.

## 2. Incremental / non-disruptive GC (eliminates the cold-cache cliff)

Instead of stop-the-world wipes, continuously keep disk usage between a high-water and low-water mark (e.g., trigger at 80%, evict down to 60%).

- **Watermark LRU + Mark-and-Sweep (BuildKit / Bazel style)**
  - **Track recency cheaply:** Record `last_used` on `ActionResult` hits lazily (e.g., touch/update at most once per day/week—the same pattern `cache.History` already uses for `Used` in [`docs/developer/storage.md`](docs/developer/storage.md#L217-L219)).
  - **Sweep records first:** Evict oldest `ac/<key>` entries until under budget.
  - **Mark-and-sweep blobs & images:** Mark blobs and `vamos-cache:<image ID>` tags referenced by remaining `ActionResult`s, `TagRecord`s, and active jobs; delete unreferenced items **older than a grace window** (e.g., 1 hour) so concurrent source uploads or in-flight builds can't race with deletion—removing the need for an exclusive lock.
- **Tiered retention policies by artifact class**
  - Different budgets/TTLs for different kinds of data:
    - **Logs & traces:** shortest TTL / smallest cap (only needed for diagnostics).
    - **Task output trees & intermediate layers:** LRU by size budget.
    - **Pulled base images & `TagRecord`s:** longest TTL (already preserved by `prune` today).
    - **Target history:** already has a 100-day retention window (`cache.HistoryRetention`).
- **Rotating generation buckets (coarse-grained GC)**
  - If per-object mark-and-sweep feels too complex, partition `cas/` and `ac/` into time- or size-bounded buckets (e.g., daily epochs). Reads check newest→oldest (optionally promoting hits to the current bucket). Reclaiming space is an O(1) delete of the oldest bucket once no active job references its generation.

## 3. Close the remote-mode gaps (workers & registry)

Even with perfect coordinator GC, remote deployments still accumulate disk in two places:

- **Worker local container store GC**
  - Workers already run a background cleanup loop for old tool-cache epochs ([`docs/developer/remote-execution.md`](docs/developer/remote-execution.md#L425-L433)).
  - Extend that loop to monitor buildah container storage disk usage and prune unpinned/LRU images locally when above a watermark (pinning images in use by active attempt subprocesses).
  - *Simpler alternative for stateless workers:* recycle ephemeral worker pods periodically or on disk-pressure eviction so `emptyDir` resets cleanly.
- **Per-directory tool-cache eviction**
  - Since tool caches are unmanaged and safe to drop anytime, both local runners and workers can evict least-recently-used `<workspace>/<label>/<env>` directories when `tool-caches/` exceeds a byte cap, rather than waiting for a full cache-epoch bump that wipes *all* tool caches.
- **Registry garbage collection**
  - Standard CNCF Distribution needs offline/read-only GC to reclaim deleted tags. Options:
    1. Ship an optional Helm `CronJob` that coordinates a brief drain + `registry garbage-collect`.
    2. Recommend/support registries with online GC (e.g., Zot, Harbor, or cloud registries with lifecycle policies) so incremental tag deletion reclaims space automatically without pausing builds.

## Comparison

| Approach | Solves cold-cache cliff? | Needs idle / exclusive lock? | Effort |
| --- | --- | --- | --- |
| **Scheduled `CronJob` / timer** | No | Yes (retries until idle) | Minimal |
| **Drain-and-prune / idle trigger** | No | Brief drain window | Low |
| **Rotating generation buckets** | Partially | No (fenced by generation) | Medium |
| **Watermark LRU + mark-and-sweep** | Yes | No (grace window handles races) | Medium–High |
| **Worker store GC + tool-cache cap** | Yes (for workers) | No (pins active attempts) | Low–Medium |

## Pragmatic path

If quick relief is needed first, add a **coordinator idle/drain prune** + **Helm `CronJob`** (including registry GC) and a **worker container-store disk cap**. Longer term, **watermark LRU + grace-window mark-and-sweep** on the coordinator and local `cache.Directory` removes both the manual `prune` step and the post-prune cache-miss spike.
