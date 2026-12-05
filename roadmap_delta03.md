# Roadmap delta: single KV store (with FastCDC chunking) and job-tracking DB

This note records how the phases in [roadmap.md](roadmap.md) change under a revised storage architecture:

- **One key-value store** holds both content and action results.
  Large objects—large files and uncompressed container layers ([chunk01.md](chunk01.md), [chunk02.md](chunk02.md), [chunk03.md](chunk03.md))—are split with FastCDC 2020 into content-addressed chunks referenced by a chunk-list blob, while small objects are stored whole.
  Most objects are keyed by content hash; action results (and potentially tag/pin and history records) are keyed by their logical key.
- **A database** holds job tracking and live operational state (the job journal, submission IDs, upload-session leases, active attempts, and leader/fencing state).

## Key architectural shift: retiring the cache registry for built layers

In [roadmap.md](roadmap.md) and [design-phase1.md](design-phase1.md), remote cache storage is split between the coordinator's `cache.Directory` and a shared OCI cache registry.
If built layers are chunked as uncompressed tar streams into the same KV store as files, trees, logs, and action results:

- **No publication pins or registry-push fencing.**
  A worker writing layer chunks is protected by the same attempt/upload root as any other content write, removing Phase 1's publication pins and Phase 3's fencing for in-flight registry pushes.
- **No external registry GC.**
  Cached layer bytes live inside the KV store's own byte budget and are reclaimed by the same sweeper as files and action results.
- **No S3-vs-registry backend question.**
  The shared cache registry is no longer needed as a cache backend; only the pull-through proxy for upstream base images and destination registries for `push`/`publish` remain.

## Impact on each phase

### Phase 0: remove compatibility paths — unchanged

Still a clean prerequisite before introducing KV layouts, chunk-list formats, and fixed/versioned FastCDC parameters (Gear table, masks, size bounds).

### Phase 1: mark-and-sweep — narrows to local, workers, and root lifecycles

- **Local builds and workers** still ship as planned (local `cache.Directory`, container stores, and tool caches).
  If local exports also adopt FastCDC chunk lists ([chunk01.md](chunk01.md#where-chunks-are-kept)), local mark-and-sweep adds one hop to follow chunk-list blobs.
- **Coordinator POSIX `trash/` GC and registry publication pins are dropped.**
  Building filesystem-based `rename`/`link` eviction on the coordinator's `cache.Directory` only to replace it with a KV store in Phase 2 is throwaway work, and retiring the cache registry removes publication pins.
- **What carries forward:** the upload-session handoff and explicit root lifecycles (upload sessions, open jobs, live attempts), which are independent of the storage backend.

### Phase 2: KV store, FastCDC chunking, direct access, and KV GC — becomes the centerpiece

- **Action results move here from Phase 3.**
  Putting action results in the KV store removes `RecordStore` from the coordinator's local disk and from Phase 3's DB.
  Clients and workers read and write content chunks directly; action results can remain coordinator-read/written.
- **Whole-object identity stays unchanged.**
  Chunking is a storage and transfer detail: whole-blob SHA-256 digests and whole-layer `diffID`/`imageID` values stay intact ([chunk01.md](chunk01.md#chunk-the-uncompressed-tar-stream), [chunk02.md](chunk02.md#what-to-measure-in-vamos)), leaving action keys, `sched`, and `vamos.lock` unchanged.
  Workers push/pull layer chunks directly to/from the KV store (reassembling uncompressed tar streams and verifying `diffID`; compressing only when pushing to a destination registry), and clients pull layers for `load`/`save` directly.
- **Reachability-aware GC is required on the KV store (not per-key LRU/TTL).**
  Because FastCDC chunks are shared across many builds of a layer or file, evicting a single chunk breaks every object referencing it, breaks in-flight builds (especially uploaded source files, which workers cannot rebuild), and loses cost-aware eviction (`Provenance.Took`).
  Marking adds one hop (`ActionResult -> tree / image config -> chunk list -> chunks`), and deletion safety must use KV-store primitives (conditional delete, versioning, or grace windows) rather than POSIX `trash/` renames.
- **Chunk size is coupled to KV and GC overhead.**
  [chunk01.md](chunk01.md#design-constraints) suggests ~64 KiB average (16–256 KiB), while [chunk02.md](chunk02.md#evidence-for-build-artifacts) cites REAPI's 512 KiB average (128 KiB–2 MiB).
  Measuring dedup ratio vs. chunk count first directly informs both transfer request overhead and mark-and-sweep key-scan cost.

### Phase 3: job-tracking DB — smaller and decoupled

- **Operational state only:** job journal, submission IDs, upload-session leases, active attempts, and leader election/fencing.
  No cache records and no registry-push fencing.
- **Independent of direct client/worker access:** once the coordinator uses the KV store and job DB, multiple coordinators or a standby share both cache and job state.
  Phase 3 can therefore be ordered before or in parallel with direct client/worker KV access if HA/failover is higher priority than coordinator bandwidth.
- **Sweeper integration:** the elected sweeper reads live roots from the DB and sweeps the KV store, with no global quiet moment.

## Resulting phase structure

| Phase | Work |
| --- | --- |
| 0 | Remove compatibility paths (unchanged) |
| 1 | Local and worker eviction, plus coordinator root protocols (upload-session handoff); skip coordinator `trash/` GC and registry publication pins |
| 2 | Single KV store with FastCDC chunking for content (including built layers) and action results, KV mark-and-sweep, and direct client/worker content access; retire the shared cache registry |
| 3 | Job-tracking DB (job journal, submission IDs, leases/roots, leader fencing) — can precede direct client/worker KV access if HA is needed first |

## Open decisions to settle in the Phase 2 / 3 designs

- **Non-result cache records:** whether tag/pin records, target history, and trace indexes live in the KV store alongside action results or in the DB.
- **KV deletion protocol:** how concurrent reads/writes and sweep deletes stay safe without POSIX atomic `rename`/`link`.
- **Chunk size parameters:** benchmarked target/min/max sizes balancing layer deduplication against KV request and sweep overhead.
- **Ordering of direct access vs. job DB:** whether to ship direct client/worker KV access before the job-tracking DB (bandwidth first) or vice versa (HA first).
