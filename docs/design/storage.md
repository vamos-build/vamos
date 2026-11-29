---
title: "Storage and identity"
description: "The three storage layers, action keys, image identity, lockfile pins, target history, tool caches and local pruning."
---

This document describes how Vamos stores, identifies, caches, and prunes build artifacts in a standalone local build.
Remote execution proxies these stores over HTTP and adds a shared cache registry and generation-fenced pruning;
see [Remote execution](remote-execution.md) for the distributed extensions.

## The three storage layers

Build execution relies on three storage layers, plus the project's committed lockfile:

```mermaid
flowchart LR
    subgraph cachepkg["cache.Directory, beside the container store"]
        content[("Content store<br/>graph blobs, source and output trees,<br/>logs, exported image blobs")]
        records[("Record store<br/>action results, tag records,<br/>target history")]
    end
    cstore[("Executor's container store<br/>images, named in the cache repository")]
    lock[/"vamos.lock in the project<br/>pins: tag → digest"/]

    load["load (client)"] -- "sources, graph" --> content
    lock -- "pins" --> load
    sched["sched.Sharing"] -- "SetResult, SetTag" --> records
    runner["Runner"] -- "trees, logs" --> content
    runner -- "images" --> cstore
    finish["finish (client)"] -- "reads" --> content
```

Each store has a single role:

- The **content store** is a content-addressed object store holding immutable blobs keyed by sha256 digest:
  serialized graphs, captured source trees, task output trees, build logs, and exported image blobs.
- The **record store** maps action keys to execution results, image tags and pins to resolved manifests,
  and each configured target of a named workspace to its [target history](#target-history).
- The **container store** is the executor's buildah storage holding container layer filesystems and images.

The content and record stores are defined as Go interfaces in [cache](../../internal/cache/doc.go),
implemented on disk by `cache.Directory` for production builds and in memory by `cache.Memory` for tests.
`run.CacheDir` places `cache.Directory` alongside buildah's storage, typically at `/var/lib/containers/vamos`,
so persisting `/var/lib/containers` preserves both container layers and build metadata.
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

| Identifier | Subsystem owner | Purpose |
| --- | --- | --- |
| Configured target | `load.confLabel` | Distinguishes targets across configuration variants during load |
| Graph blob digest | `graph.Encode`, `api.GraphRequest.Graph` | Content address of an immutable build plan |
| Action key | `sched.Action`, `Scheduler.inputs` | Identifies identical target execution inputs for cache reuse |
| Target identity | `graph.Node.Target`, `load` | A configured target's label, platform, and parameter values, stable across invocations |
| Target history name | `sched.HistoryName` | Digest of workspace name and target identity, naming its history record |
| History fingerprint | `cache.HistoryEntry.Fingerprint` | Action key plus supplier identities, compared on cache hits against the newest entry |
| File tree digest | `cache.Tree` | Addresses file hierarchies independently of file modification times |
| Image ID / manifest digest | `api.Result`, `cache.TagRecord` | Addresses OCI image configs and registry manifests |

### Action keys

An action key is the sha256 digest of a serialized `sched.Action`.
It includes every input that affects the execution outcome and excludes non-deterministic or placement metadata.
Because target labels and graph positions stay outside the key,
renaming a target or moving it between `BUILD` files preserves cache hits.

```mermaid
flowchart LR
    subgraph inputs["In the key"]
        kind["kind: layer, task, resolve"]
        base["base image ID or scratch"]
        plat["image platform<br/>(layers)"]
        steps["steps, including<br/>source trees and task epochs"]
        cfg["command, entrypoint,<br/>task output selection"]
        sec["secret IDs and how<br/>each is given"]
        tc["tool caches: path, label,<br/>owner and group"]
        ver["ActionVersion"]
    end
    subgraph outside["Outside the key"]
        names["target names, positions"]
        prov["provenance, emulation"]
        runp["platform it runs on"]
        locs["image locations"]
        ts["--timestamp"]
        secv["secret values"]
        tcv["what a tool cache holds,<br/>workspace name, environment"]
    end
    inputs --> key(("action key"))
    outside -. "never" .-x key
```

Secret handling keeps plaintext values completely out of keys and persistent stores:

- An action key includes each secret's identifier and mount path or environment binding,
  never its plaintext value or the host path where `--secret` read it.
  Rotating a secret value therefore does not invalidate cached results when commands are unchanged.
- Plaintext secret values travel strictly in memory through `api.GraphRequest.Secrets` and `sched.Request.Secrets`,
  and are never serialized to JSON or written to disk records.
- During execution, the runner writes each secret to a process-private temporary file,
  mounts it into the buildah container, and unlinks it immediately after the step completes.

Each `ActionResult` also records a `cache.Provenance` describing the host platform, isolation mode,
capabilities, Vamos version, emulation flag, and run timing.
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
If validation fails—including for partial pulls left by `insecure_allow_unpredictable_image_contents` in
`storage.conf`—the cached result is treated as a miss.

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
When a cached instance is complete and the backend `Checker` accepts it—locally, confirming the image still exists
in container storage—`Scheduler.resolve` returns immediately without contacting any registry.
Within a single job, `Scheduler.resolve` pins the tag's multi-platform index manifest so all platform variants
resolve from the same index even if the upstream tag moves mid-build.
Before accepting a local image, the runner verifies it matches both the recorded manifest digest
and the requested architecture.

Cache invalidation is independent of tag resolution:
`--rebuild` re-runs target roots without re-resolving base pulls, while `vamos update` refreshes `vamos.lock`
against upstream registries.

## Target history

The record store maintains a history for each configured layer and task of a named workspace
so the scheduler can explain why a cache miss occurred.
A `cache.History` record is keyed by `sched.HistoryName` (the digest of workspace name and `graph.Node.Target`)
and stores recent actions most-recent-first, each action key once, along with supplier identities
and source file trees shared across entries by tree digest.
History references no content blobs, so it survives cache prunes alongside tag records.

Unlike results and tags, which are replaced whole, history records are appended to:
`AddHistory` reads, extends, and atomically renames `history/<hex>` under a lock so concurrent builds never drop
each other's entries.
Reads take no lock; `AddHistory` and `PruneHistory` take an in-process lock followed by a non-blocking exclusive
`flock` on `history/lock`, retried up to 10 seconds or until the context ends.
A lock timeout fails only that history update, never the target itself.
`cache.Memory` provides the same atomicity under its mutex, and `ClearResults` leaves `history/` untouched.

Each record is capped at `cache.MaxHistorySize` (16 MiB):
`AddHistory` drops the oldest entries until the record fits, keeps only tree digests for the newest entry's largest
trees if needed, and skips storing an oversized entry while still updating `Newest` and `Used`.
Fields are encoded with `Newest` and `Used` first so `Newest` reads the head without decoding entries.

Using this history, `sched.attribute` classifies every miss in priority order:

1. `forced`: `--rebuild` named the target.
2. `lost`: a cached result existed but failed validation, or history already contains the action key.
3. `new`: history has no entry for the current `sched.ActionVersion`.
4. Comparing against the nearest entry of the current version (most recent breaking ties):
   `own-inputs`, `upstream` (base pull moved alone), or `dependency` (supplier output changed alone).

A miss reads the full history once and records the new entry once the target succeeds.
A hit reads only the history head, updating the record only when its fingerprint is not `Newest`
or `Used` is more than a week old, keeping `Used` current within a week of reuse.

## Tool caches

A [tool cache](../user/reference/build/tool-cache.md) is a mutable directory kept between builds
and bind-mounted into `run()` steps (for example, Go's build cache).
It lives beside the three stores, never inside them: nothing in a tool cache is content-addressed,
and no action key, record, or image references its contents.

**Trust model.** Declaring a tool cache asserts that its contents affect only build speed, never build outputs.
Vamos does not verify cache contents.
Action keys therefore include only how a mount shapes the container (mount path, cache label, owner, and group),
never what the cache holds, where it lives on disk, the workspace name, or its environment key—all of which travel
in `sched.Request` as execution metadata.
Because a tool cache never alters outputs, any executor may supply an empty directory (for instance under
`--no-tool-caches`) and the build still succeeds.

**On-disk layout.** Standalone builds store tool caches under `tool-caches/` inside `cache.Directory`:

```text
tool-caches/
  <sha256 of the workspace name>/
    <sha256 of the canonical label>/
      label                         the label, for diagnostics
      <owner>-<group>-<mapping>-<environment>/
                                    numeric IDs, digest of builder ID mappings (or host),
                                    and the environment's image ID (or digest of scratch/<platform>)
        data/                       mounted directory, owned by the rule's owner and group on the host
```

Digests keep `/` and `:` out of directory names and keep the workspace name out of the container's mount table.
Separate leaves per owner, group, ID mapping, and environment avoid ever `chown`ing directories and prevent tools
whose own caches miss image changes (such as cgo against updated C headers) from reusing incompatible state.
The environment is the image ID of the base specified by the mount (or the target's base),
resolved by the scheduler into `sched.Request.CacheEnvironments`; scratch targets partition by platform.
Including the environment in the leaf name rather than as a parent directory prevents racing renames from swapping
an empty parent directory.
Directories are created under a `.tmp-` sibling and renamed into place so concurrent attempts never see a half-made
cache; directories left by older versions or killed processes are never mounted and are cleaned up on the next prune.

```mermaid
flowchart TD
    start{"runner keeps caches?<br/>localRunner.toolCacheRoot"}
    clean{"request asks for<br/>empty caches?<br/>sched.Request.NoToolCaches"}
    name{"workspace name valid?<br/>graph.CheckWorkspaceName"}
    temp["an empty directory of the attempt's own,<br/>in its container's directory,<br/>deleted as the attempt ends"]
    env{"request names the cache's<br/>environment?<br/>sched.Request.CacheEnvironments"}
    keep["the workspace's cache,<br/>tool-caches/&lt;workspace&gt;/&lt;label&gt;/<br/>&lt;owner&gt;-&lt;group&gt;-&lt;mapping&gt;-&lt;environment&gt;/data"]
    fail["the attempt fails"]
    start -- "no" --> temp
    start -- yes --> clean
    clean -- yes --> temp
    clean -- no --> name
    name -- no --> fail
    name -- yes --> env
    env -- no --> fail
    env -- yes --> keep
```

**Lifetime and repair.** Persistent tool caches grow across builds (including unused environments) until pruned.
Temporary empty caches live inside the buildah container's directory on the store volume and are removed by the
runner before deleting the container so cleanup does not hold container-store locks.
If a cache leaf is missing its `data/` directory (for example, after an interrupted delete), the runner recreates
`data/` under a `.tmp-` name and atomically installs it with `renameat2` (`RENAME_NOREPLACE`);
if the kernel refuses the rename, the attempt falls back to a temporary empty directory and logs the event.
The runner validates every mount path in the container before steps begin, before each `run()` step, and after the
last; see [run](../../internal/run/doc.go).

Worker tool caches and coordinator cache epochs are described in
[Remote execution](remote-execution.md#tool-caches-on-workers-and-cache-epochs).

## Pruning and local locking

Pruning removes action results, content blobs, cached layer images, and standalone tool caches.
It preserves resolved tag records, pulled base images (whose cache-repository tag is restored on the next resolve),
and recently used target history: `PruneHistory` deletes only history records whose `Used` timestamp is older than
`cache.HistoryRetention` (100 days), continuing past individual deletion errors.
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

- Regular builds hold a shared lock from source capture through finish, ensuring pruning never deletes a mounted
  tool cache or in-use blob.
- Pruning upgrades to an exclusive lock without waiting; if any build holds a shared lock (or any executor job is
  running), prune fails immediately.
  Likewise, a build starting during a prune fails immediately.
- Under the exclusive lock, a standalone prune renames `tool-caches/` aside and removes it after downgrading back to
  a shared lock, counting each removed leaf directory.

Kernel file locks work only on a single host.
For distributed pruning across a coordinator, clients, and workers, see
[Remote execution](remote-execution.md#generation-fenced-pruning).
