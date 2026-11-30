---
title: "Storage and identity"
description: "The four stores, action keys, image identity, lockfile pins, target history, tool caches and local pruning."
---

This document describes how Vamos stores, identifies, caches, and prunes build artifacts in a standalone local build.
Remote execution proxies these stores over HTTP and adds a shared cache registry and generation-fenced pruning;
see [Remote execution](remote-execution.md) for the distributed extensions.

## Stores

Build execution uses four kinds of storage, plus the project's committed lockfile:

```mermaid
flowchart LR
    subgraph cachepkg["cache.Directory, beside the container store"]
        content[("<i>Content store</i><hr/>file trees<br/>graph blobs<br/>build logs<br/>image blobs")]
        records[("<i>Record store</i><hr/>action results<br/>tag records<br/>target history")]
        tools[("<i>Tool caches</i><hr/>mutable directories<br/>for run() steps")]
    end
    cstore[("<i>Container store</i><hr/>image layers<br/>image manifests")]
    lock[/"vamos.lock in the project<br/>pins: tag → digest"/]

    load["load (client)"] -- "sources, graph" --> content
    lock -- "pins" --> load
    sched["sched.Sharing"] -- "SetResult, SetTag" --> records
    runner["Runner"] -- "trees, logs" --> content
    runner -- "mounts" --> tools
    runner -- "images" --> cstore
    finish["finish (client)"] -- "reads" --> content
```

Three stores hold managed, content-addressed or indexed build state
that Vamos verifies and references from action results;
the fourth holds unmanaged scratch directories for build speed:

- The **content store** is a content-addressed object store holding immutable blobs keyed by sha256 digest:
  serialized graphs, captured source trees, task output trees, build logs, and exported image blobs.
- The **record store** maps action keys to execution results, image tags and pins to resolved manifests,
  and each configured target of a named workspace to its [target history](#target-history).
- The **container store** is the executor's buildah storage holding container layer filesystems and images.
- **[Tool caches](#tool-caches)** are unmanaged, mutable directories kept between builds and bind-mounted into
  `run()` steps (such as Go's build cache).
  Nothing in a tool cache is content-addressed, verified, or referenced by any key, record, or image,
  so any executor can safely supply an empty directory instead.

Record metadata alone cannot guarantee that referenced image layers or blobs remain intact on disk.
Content is verified against its digest as it is read:

| Corrupted resource | System response |
| --- | --- |
| Task output files in content store | The task re-executes to regenerate output files |
| Captured workspace source files | The build fails; only the client can re-read local files |
| Cached execution log | The result is treated as a cache miss and re-executes |

When a read detects corruption, the store deletes the corrupted file immediately
so a subsequent write can restore valid content.
Build traces are also stored as content blobs and referenced from `ActionResult`;
see [Observability](observability.md#build-traces) for how traces are stored and read.

## Identities

Distinct identifiers track artifacts across the build lifecycle:

| Identifier | Purpose |
| --- | --- |
| Configured target | `load.confLabel`<br/>Distinguishes targets across configuration variants during load |
| Graph blob digest | `graph.Encode`, `api.GraphRequest.Graph`<br/>Content address of an immutable build plan |
| Action key | `sched.Action`, `Scheduler.inputs`<br/>Identifies identical target execution inputs for cache reuse |
| Target identity | `graph.Node.Target`, `load`<br/>A configured target's label, platform, and parameter values, stable across invocations |
| Target history name | `sched.HistoryName`<br/>Digest of workspace name and target identity, naming its history record |
| History fingerprint | `cache.HistoryEntry.Fingerprint`<br/>Action key plus supplier identities, compared on cache hits against the newest entry |
| File tree digest | `cache.Tree`<br/>Addresses file hierarchies independently of file modification times |
| Image ID / manifest digest | `api.Result`, `cache.TagRecord`<br/>Addresses OCI image configs and registry manifests |

### Action keys

An action key is the sha256 digest of a serialized `sched.Action`.
It includes every input that affects the execution outcome and excludes non-deterministic or placement metadata.
Because target labels and graph positions stay outside the key,
renaming a target or moving it between `BUILD` files preserves cache hits.

**Included in the action key:**

| Input | Description |
| --- | --- |
| Kind | Whether the action is a `layer`, `task`, or `resolve` |
| Base image | Base image ID (OCI config digest) or `scratch` |
| Image platform | Target OS and architecture for layers (for example, `linux/arm64`) |
| Steps | Ordered build steps, including captured source tree digests and task epochs |
| Container and output config | `cmd`, `entrypoint`, and task output selection paths |
| Secret bindings | Secret IDs and how each is exposed (mount path or environment variable) |
| Tool cache declarations | Mount path, cache label, owner, and group for each mounted cache |
| `ActionVersion` | Schema version bumped whenever key inputs or execution semantics change |

**Excluded from the action key:**

| Excluded metadata | Why it stays out |
| --- | --- |
| Target labels and positions | Renaming a target or moving it between `BUILD` files preserves cache hits |
| Provenance and emulation | Host details, Vamos version, and whether emulation ran are recorded for diagnostics without fragmenting the cache |
| Execution platform (`RunPlatform`) | Where the action ran does not change its declared inputs or outputs |
| Image locations | Where an image's bytes happen to be stored (local store or registry) is independent of image content |
| `--timestamp` | Applies only as a minimum epoch for newly executed targets; never invalidates cached entries |
| Secret values | Plaintext values and host `--secret` paths stay out so rotating a secret does not invalidate unchanged builds |
| Tool cache state | Cache contents, workspace name, and environment key affect only build speed, not declared outputs |

Secret handling keeps plaintext values completely out of keys and persistent stores:

- An action key includes each secret's identifier and mount path or environment binding,
  never its plaintext value or the host path where `--secret` read it.
  Rotating a secret value therefore does not invalidate cached results when commands are unchanged.
- Plaintext secret values travel strictly in memory through `api.GraphRequest.Secrets` and `sched.Request.Secrets`,
  and are never serialized to JSON or written to disk records.
- During execution, the runner writes each secret to a process-private temporary file,
  mounts it into the buildah container, and unlinks it immediately after the step completes.

Each `ActionResult` also records a `cache.Provenance`
describing the host platform, isolation mode, capabilities, Vamos version, emulation flag, and run timing.
Provenance is kept for diagnostics and excluded from action keys to prevent cache fragmentation.

### Reproducible timestamps

File trees in the content store omit file modification times so identical file contents yield identical digests.
Action results instead carry an execution epoch timestamp applied to output files.
Base images supply an epoch from their image metadata,
and task steps include their epoch in the action key via `sched.Step.Epoch`.
The `--timestamp` flag sets a minimum epoch for targets that actually run;
it never invalidates cached entries, which keep their original epochs.

### Image identity and validation

An image's ID is the sha256 digest of its OCI configuration object.
Pushes and pulls preserve this ID, making image identity portable across container stores and registries.

Locally, the `run` package tracks every built or pulled image under an internal tag in the cache repository,
formatted as `<cache-repository>:<image ID>`, keeping buildah's internal store IDs confined to `run`.
Because external tools can reassign tags in container storage, `run` validates every cached image before reuse:
it confirms that the tag points to the expected image ID
and that stored layers match the digests in the image configuration.
If validation fails—including for partial pulls left by `insecure_allow_unpredictable_image_contents`
in `storage.conf`—the cached result is treated as a miss.

## Lockfile pins and repository tags

The project lockfile, `vamos.lock`, read by [load](../../internal/load/doc.go),
is the committed source of truth for base image pulls, recording the manifest digest for each repository tag.
The record store keeps two kinds of pull records:

| Record type | Lookup key | Stored content | Cache validity |
| --- | --- | --- | --- |
| Pin record | `sched.PinName`: repository name and pinned digest | Image manifest and platform instances | Immutable: a digest permanently identifies one manifest |
| Tag record | Repository tag name | Result of resolving an unpinned tag under `--pins=resolve` | Mutable: varies across machines, networks, and time |

A pinned pull reads and writes only its pin record, so moving an upstream tag does not affect pinned builds.

```mermaid
flowchart TD
    pull(["pull node"]) --> pinned{"Pinned in<br/>vamos.lock?"}
    pinned -- "yes" --> pinrec["read the pin's record"]
    pinned -- "no" --> tagrec["read the tag's record"]
    pinrec --> complete{"Complete instance<br/>for the platform, and the<br/>checker accepts it?"}
    tagrec --> complete
    complete -- "yes" --> served["served from the record,<br/>runner asked nothing"]
    complete -- "no" --> puller["runner's puller, given the record,<br/>pulls and validates"]
    puller --> write["Sharing writes the record"]
```

Each platform instance in `cache.TagInstance` records the image ID, platform, timestamp epoch, and storage locations.
When a cached instance is complete and the backend `Checker` accepts it—locally,
confirming the image still exists in container storage—`Scheduler.resolve` returns immediately
without contacting any registry.
Within a single job, `Scheduler.resolve` pins the tag's multi-platform index manifest
so all platform variants resolve from the same index even if the upstream tag moves mid-build.
Before accepting a local image,
the runner verifies it matches both the recorded manifest digest and the requested architecture.

Cache invalidation is independent of tag resolution:
`--rebuild` re-runs only the requested target roots and their index members
(leaving dependencies able to reuse cached results and without re-resolving base pulls),
while `vamos update` refreshes `vamos.lock` against upstream registries.

## Target history

When a layer or task misses the cache,
Vamos can explain *why* it missed by comparing the current action against the target's recent builds.
For every configured layer and task in a named workspace,
the record store keeps a `cache.History` record keyed by `sched.HistoryName`
(the digest of workspace name and `graph.Node.Target`).

### Explaining a cache miss

On a cache miss, `sched.attribute` classifies the cause in priority order:

| Cause | Meaning |
| --- | --- |
| `forced` | `--rebuild` forced the target (a requested root or index member) |
| `lost` | A cached result was found but failed validation, or this exact action key already appears in history (so its result was pruned or evicted) |
| `new` | History has no prior entry under the current `sched.ActionVersion` |
| `own-inputs` | Comparing against the closest prior entry (most recent breaking ties), the target's own steps, config, or source files changed |
| `upstream` | Only the resolved base `pull` changed |
| `dependency` | Only an upstream target's output changed |

### What a record stores

Each `cache.History` record stores recent actions most-recent-first (each action key at most once),
along with what supplied each input and the source file trees shared across entries by tree digest.
Because a history record stores its own summary and references no content-store blobs,
it survives cache prunes alongside tag records
(`ClearResults` leaves `history/` untouched; `PruneHistory` drops only records unused for 100 days).

To keep cache hits fast, the record encodes its small header—`Newest` (the most recent entry's fingerprint)
and `Used` (when it was last used)—ahead of the entry list:

- **On a miss**: the scheduler reads the full history once to attribute the miss,
  then appends the new entry after the target succeeds.
- **On a hit**: the scheduler reads only the header, skipping entry decoding,
  and updates the record only if the hit's fingerprint differs from `Newest` or `Used` is more than a week old
  (keeping `Used` fresh for retention).

### Concurrency and size bounds

Unlike action results and tag records, which are replaced whole, history records are appended to:

- **Locking**: reads take no lock because updates publish via atomic rename of `history/<hex>`.
  Writes (`AddHistory` and `PruneHistory`) take an in-process lock
  and a non-blocking exclusive `flock` on `history/lock`,
  retrying for up to 10 seconds or until the context ends (`cache.Memory` uses its mutex).
  If a write cannot acquire the lock, only that history update fails—never the build target itself.
- **Size cap**: each record is bounded to `cache.MaxHistorySize` (16 MiB).
  `AddHistory` trims oldest entries until the record fits;
  if the newest entry still exceeds the budget, it keeps only digests for its largest source trees,
  and skips storing an oversized entry altogether while still updating `Newest` and `Used`.

## Tool caches

A [tool cache](../user/reference/build/tool-cache.md) is a mutable directory kept between builds
and bind-mounted into `run()` steps (for example, Go's build cache).
Unlike the three managed stores above, nothing in a tool cache is content-addressed or verified,
and no action key, record, or image references its contents.

- **Trust model**: Declaring a tool cache asserts that its contents affect only build speed, never build outputs.
  Action keys therefore cover only how a mount shapes the container (mount path, cache label, owner, and group),
  never what the cache holds, its workspace name, or its environment.
  Because a cache cannot change declared outputs, any executor can safely hand an attempt an empty directory
  (for example under `--no-tool-caches`).
- **Isolation**: Persistent caches are partitioned by workspace, canonical label,
  numeric owner/group and ID mapping (so directories are never `chown`ed),
  and environment—the image ID of the mount's base image (or target platform on `scratch`),
  preventing tools like cgo from reusing state built against a different base image.
  See [On-disk layout](#on-disk-layout) for the exact path layout.
- **Lifetime**: Persistent caches grow across builds until pruned;
  temporary empty caches are discarded when their attempt ends.
  Directory creation, atomic repair, and container mount-path validation are owned by [run](../../internal/run/doc.go).

Worker tool caches and coordinator cache epochs are described
in [Remote execution](remote-execution.md#tool-caches-on-workers-and-cache-epochs).

## Pruning and local locking

Pruning removes action results, content blobs, cached layer images, and standalone tool caches.
It preserves resolved tag records, pulled base images (whose cache-repository tag is restored on the next resolve),
and recently used target history:
`PruneHistory` deletes only history records whose `Used` timestamp is older than `cache.HistoryRetention` (100 days),
continuing past individual deletion errors.
Because reuse updates `Used` at least weekly, any target built or reused within 90 days keeps its history.

`cache.Directory` does not use a process-wide build lock or multi-resource transactions,
but builds and pruning exclude each other using non-blocking kernel file locks (`flock`):

```mermaid
sequenceDiagram
    participant Client as Client (capture → finish)
    participant Dir as cache.Directory lock
    participant Prune as Directory.Prune

    Client->>Dir: open: flock shared
    Note over Client,Dir: client and local executor<br/>share one handle
    Prune->>Dir: convert to exclusive, without waiting
    Dir-->>Prune: fails immediately, naming the open store
    Client->>Dir: close
    Prune->>Dir: convert to exclusive
    Dir-->>Prune: granted
    Prune->>Prune: rename tool-caches aside, wipe store and cached images
```

- Regular builds hold a shared lock from source capture through finish,
  ensuring pruning never deletes a mounted tool cache or in-use blob.
- Pruning upgrades to an exclusive lock without waiting;
  if any build holds a shared lock (or any executor job is running), prune fails immediately.
  Likewise, a build starting during a prune fails immediately.
- Under the exclusive lock, a standalone prune renames `tool-caches/` aside
  and removes it after downgrading back to a shared lock, counting each removed leaf directory.

Kernel file locks work only on a single host.
For distributed pruning across a coordinator, clients, and workers,
see [Remote execution](remote-execution.md#generation-fenced-pruning).

## Interfaces and on-disk layout

### Go interfaces and data model

The content and record stores are defined as Go interfaces in [cache](../../internal/cache/doc.go),
implemented on disk by `cache.Directory` for production builds and in memory by `cache.Memory` for tests.
Clients obtain their content store handle from the executor they connect to.

```mermaid
classDiagram
    direction LR
    class ContentStore {
        <<interface>>
        +Has(b Blob)
        +Missing(blobs)
        +Put(r, limit) Blob
        +Import(b, r)
        +Get(b) ReadCloser
        +ReadMany(blobs, limit)
        +Stat(digest) Blob
        +ClearContent() int
    }
    class RecordStore {
        <<interface>>
        +Result(key) ActionResult
        +SetResult(key, r)
        +Tag(name) TagRecord
        +SetTag(name, r)
        +ClearResults() int
        +Generation() uint64
        +CacheEpoch() (uint64, string)
        +History(name) History
        +Newest(name) HistoryHead
        +AddHistory(name, entry, trees, keep)
        +PruneHistory(before) int
    }
    class Directory["cache.Directory"]
    class Memory["cache.Memory"]
    ContentStore <|.. Directory
    RecordStore <|.. Directory
    ContentStore <|.. Memory
    RecordStore <|.. Memory

    class Blob {
        Digest
        Size
    }
    class ActionResult {
        Image, an image ID
        Platform
        Index
        Epoch
    }
    class Location {
        where the image bytes are
    }
    class Provenance {
        Platform, Isolation
        Capabilities, Version
        Emulated
        Started, Took
    }
    class History {
        Newest, a fingerprint
        Used
        Trees, files by tree digest
    }
    class HistoryEntry {
        Key, ActionVersion
        Recorded, Action
    }
    class Supplier {
        Target
        Image, Manifest of a pull
        Tree of a source
    }
    class TagRecord {
        Digest
        MIMEType
        Manifest
    }
    class TagInstance {
        Image ID, Platform
        Epoch, Locations
    }
    ActionResult "1" o-- "*" Location : Locations
    ActionResult o-- "0..1" Blob : Output tree
    ActionResult o-- "0..1" Blob : Log
    ActionResult o-- "0..1" Provenance
    History "1" *-- "*" HistoryEntry : most recent first
    HistoryEntry *-- "*" Supplier : Base, Adds
    TagRecord "1" *-- "*" TagInstance : by platform
    TagInstance o-- "*" Location
    RecordStore ..> ActionResult : by action key
    RecordStore ..> TagRecord : by tag or pin name
    RecordStore ..> History : by workspace and target
```

### On-disk layout

`run.CacheDir` places `cache.Directory` alongside buildah's container storage, typically at `/var/lib/containers/vamos`,
so persisting `/var/lib/containers` preserves both container layers and build metadata:

```text
/var/lib/containers/vamos/
├── cas/sha256/<hex>                     content store blobs
├── ac/<action key hex>                  record store: action results
├── tags/<sha256 of tag or pin name>     record store: tag and pin records
├── history/
│   ├── lock                             exclusive flock for history writes
│   └── <history name hex>               record store: target history records
├── tool-caches/
│   └── <sha256 of workspace name>/
│       └── <sha256 of canonical label>/
│           ├── label                    canonical label, for diagnostics
│           └── <owner>-<group>-<mapping>-<environment>/
│               └── data/                bind-mounted directory, owned on the host
├── tmp/                                 pending writes before atomic rename
└── generation                           monotonic prune counter
```

All blob and record writes stage temporary files under `tmp/` (or `.tmp-` siblings for tool caches)
and publish via atomic rename so concurrent readers never observe partial files.
