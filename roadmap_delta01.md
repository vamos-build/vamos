# Roadmap delta 01: one content store, chunked

This delta changes [the roadmap](roadmap.md).
Content and action results share one pluggable content store, and job tracking moves to a database.
Large objects, including container layers, are stored and transferred as content-defined chunks.
The content store replaces the coordinator's content directory, the cache registry and the OCI pull-through caches.

Phase 0 is unchanged.
Phase 1 keeps its outcome, but its coordinator sweep is written against the store's primitives.
Phases 2 and 3 are recut by kind of state rather than by interface:

| Phase | Work in the roadmap | Work after this delta |
| --- | --- | --- |
| 0 | Remove compatibility paths | Unchanged |
| 1 | Mark-and-sweep | Unchanged outcome; deletion becomes a store primitive |
| 2 | Direct access to the content store | The content store: content, results, tags and chunks, accessed directly |
| 3 | A state store interface | The job database: the job journal, submission IDs, roots, and electing the sweeper |

Phase 2 must come before phase 3.
A standby coordinator helps only once nothing it needs is on the primary's disk.
After phase 2, only job state is left there, so phase 3 leaves the coordinator stateless.

## Phase 1: what changes

**Deletion is a store primitive.**
The sweep calls two operations:
record a use, and delete an object only if it has not been used since a given time.
The [deletion protocol](design-phase1.md#the-deletion-protocol), with `trash/` and restores by link,
is how a filesystem implements the second.
A transactional store implements it in one transaction.
The coordinator's sweep then moves to the content store in phase 2 without change.
Local caches need the filesystem implementation anyway, so none of it is throwaway.

**Registry handling is transitional.**
Publication pins and the table of unreachable `vamos-cache` tags protect the cache registry,
which phase 2 replaces.

Unchanged: local eviction, worker eviction, roots, the horizon, budgets, and `vamos prune --all`.

**To decide in the design:**
whether coordinator eviction ships with publication pins,
or waits for phase 2 and leaves the cache registry to manual cleanup until then.

## Phase 2: the content store

**Outcome.**
One content store holds content blobs, chunks, action results and tag records.
Clients and workers read and write it directly,
and the coordinator hands out access instead of carrying bytes.
Built layers and base images are kept in it as chunks,
so neither the cache registry nor the pull-through caches remain on the build path.

**Safety requirement.**
Phase 1's requirement holds against the new store:
every artifact stays from its upload through its delivery,
and anything a caller was told exists stays until whatever relies on it has finished.
Only content-addressed keys may be written by clients.
An action result cannot be checked against its key, so only the coordinator, or an authenticated worker, writes one.

**Depends on.**
Phase 1's handoff of an upload to the job that submits it, which also protects chunks uploaded before their chunk list.

**Decided.**

- **The store is a pluggable module.**
  Its interface states what eviction needs:
  recording a use cheaply, a conditional delete, listing keys for the sweep, and a maximum value size.
  The filesystem is the first implementation, and local builds keep using it.
  This keeps the roadmap's rejection of an embedded database for local builds.
- **A backend splits a chunk larger than its maximum value internally**,
  so that chunk identity never depends on the backend.
- **Identity ignores chunking.**
  An object's key is the sha256 of its whole content, and its value lists its chunks.
  A layer is keyed by its uncompressed digest, its diffID.
  So `ActionResult`, trees, image IDs, action keys and tags do not change,
  and reassembled bytes are verified against the whole digest, as reads are today.
- **FastCDC, with the parameters of the 2020 paper**
  (Xia et al., *IEEE TPDS* 31(9), [2020-xia.pdf](2020-xia.pdf)):
  the Gear table of its reference implementation, normalization level 2, its masks,
  and rolling two bytes each time, which gives the same cut points as rolling one.
  The Remote Execution API's variant, with its MD5-derived Gear table and its test vectors, is not followed.
- **The chunking scheme is a named version constant**, as phase 0 does for protocol versions.
  A change to it chunks everything again, so each chunk list records the scheme it used.
- **Layers are chunked from the uncompressed tar stream.**
  Compressed blobs share almost no chunks after a small change.
  The container store keeps unpacked layers and is not chunked.
- **Blobs smaller than the maximum chunk size are stored whole.**
- **No measurement study comes before chunking.**
  The papers and production use already establish FastCDC.
  Phase 1's metrics, with bytes reused per push and stored bytes per layer, confirm the choice after it ships.
- **Workers keep no chunk cache.**
  A worker keeps the images it needs in its container store, as today.
  To pull a layer it lacks, it fetches the layer's chunk list and every chunk.
  That costs about what a pull from a pull-through cache costs today.
  To push an image, it skips each layer whose diffID already has a chunk list in the store,
  chunks the rest, and uploads only the chunks the store lacks, under an upload session.
- **Base images keep their upstream digests.**
  A base image is stored as chunks, with each layer's upstream descriptor beside its chunk list:
  the compressed digest, size and media type.
  Pushing an image to a destination then takes the first of these that applies to each base layer:
  1. The destination already has the digest, so nothing is uploaded.
  2. The layer comes from the same registry, so the registry mounts it from the source repository.
  3. The original compressed blob is streamed from upstream by its digest.
  4. Only if upstream no longer has it is the layer compressed again from its chunks, under a new digest.

  Compressing again cannot reproduce upstream's bytes in general.
  Gzip permits many encodings of the same input.
  The manifest does not record which encoder, version or level made a layer,
  and the gzip header can carry a timestamp and a file name.
  Tools that reconstruct a deflate stream, such as preflate, were considered and rejected as too much machinery.

**To decide in the design:**

- The backends to support after the filesystem, and so whether stores are transactional or object stores.
  An object store without a conditional delete needs a deletion protocol of its own.
- How a direct read records a use, throttled to at most once per granularity `G`,
  now that many clients and workers read directly.
- The target chunk size and its minimum and maximum.
  The paper's masks are for an 8 KB target.
  A larger target, such as 512 KiB, reduces per-chunk metadata and requests,
  but needs masks derived by the paper's zero-padding rule.
- Whether chunks are stored compressed, for example with zstd.
- A conditional delete of an action result compares its version as well as its last use,
  so that it never removes a newer result written under the same key.
  How the version is represented is open.
- Whether `vamos prune --all` switches to a new key prefix per generation and deletes the old range in the background.
- Whether the sweep marks through chunk lists, or the store keeps reference counts.
- Whether layers are later chunked at file boundaries, so that they share chunks with `cache.Tree` file blobs.

## Phase 3: the job database

**Outcome.**
The job journal, submission IDs and the roots that protect artifacts,
which are upload sessions, jobs and attempts, move behind a job database interface.
Today's disk is its first implementation.
With the content store from phase 2, a replicated database makes the coordinator stateless,
and an active/passive coordinator becomes a matter of a new implementation.

**Safety requirement.**
The sweep reads roots from the job database and deletes from the content store,
and no transaction spans both.
Deletion stays safe through phase 1's mechanisms alone:
refresh on every answer that something exists, the horizon, and the conditional delete.
The design must show that argument for every root.

**Depends on.**
Phase 2, so that nothing a standby needs remains on the primary's disk.
Phase 1, so that a sweeper elected through the database needs no barrier.

**To decide in the design:**
the database, such as Postgres or an embedded replicated log;
how the coordinator's instance ID becomes a cluster ID with a leader term;
and fencing for failover, as in the roadmap.
