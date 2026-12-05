# Content-defined chunking: choosing an algorithm

This note summarizes four papers on content-defined chunking (CDC)
and recommends FastCDC, as revised in its 2020 journal version, for chunking container layers in Vamos's own cache.
Successive builds of a layer often differ in only a few files,
yet today each new layer is stored and transferred whole.
See [Applying it to layers](#applying-it-to-layers) for how the algorithm fits Vamos's layer handling.

## The idea (LBFS, 2001)

Muthitacharoen, Chen and Mazières, *A Low-bandwidth Network File System* (SOSP 2001), §3.1.

- Fixed-size blocks fail when bytes are inserted or removed:
  one byte at the start of a file shifts every boundary and changes every block's hash.
- LBFS instead sets boundaries by content.
  It computes a Rabin fingerprint over every overlapping 48-byte window
  and cuts when the low 13 bits equal a chosen value, giving 8 KB chunks on average.
  An edit then only changes the chunks around it.
- To avoid pathological cases, LBFS adds a 2 KB minimum and a 64 KB maximum.
  A long run of zeros never produces a cut, and without a minimum the index can grow as large as the data.
- Measured on `/usr/local`: the minimum suppressed 11,379 breakpoints, while the maximum forced only 75.

Content-defined chunking is now standard in backup tools (restic, Borg, casync), in Hugging Face's Xet storage,
and in a proposal for the Remote Execution API (`bazelbuild/remote-apis` PR #282).

## FastCDC (2016) and its revision (2020)

Xia et al., USENIX ATC 2016, and IEEE TPDS 31(9), 2020.
FastCDC is built on the **Gear** rolling hash, `fp = (fp << 1) + Gear[byte]`, where `Gear` holds 256 random 64-bit values.
Gear costs a shift, an add and a table lookup per byte, against Rabin's polynomial arithmetic.

| Technique | What it does | Effect reported |
| --- | --- | --- |
| Zero-padded mask | Spreads the mask's 1-bits through the upper hash bits, so a cut depends on about 48 bytes rather than 13. The test becomes `!(fp & mask)`. | Plain Gear loses deduplication on tarballs, web snapshots and VM images; this fix brings it within about 1.4% of Rabin |
| Sub-minimum skipping | Does not hash the first *min* bytes of a chunk | 1.5× faster with a 2 KB minimum; mean chunk size becomes about *expected + min*; loses 2–15% deduplication on its own |
| Normalized chunking (NC) | Uses a stricter mask before the target size and a looser one after it. "NC-2" uses 15 bits, then 11, around 8 KB. | Chunk sizes cluster around the target; recovers the deduplication lost to skipping |
| Rolling two bytes at a time (2020) | Processes two bytes per step, using a second, pre-shifted table | 30–40% faster, with **identical cut points** |

The 2016 masks for an 8 KB target, with a 2 KB minimum and 64 KB maximum:

```text
MaskS = 0x0003590703530000   // 15 bits, before 8 KB
MaskA = 0x0000d90303530000   // 13 bits, without NC
MaskL = 0x0000d90003530000   // 11 bits, after 8 KB
```

Results from the 2020 paper, on seven datasets of up to 2.1 TB:

- 3–12× faster than Rabin- and AE-based chunkers, with the same or better deduplication.
- In the Destor deduplication system, overall throughput rose 1.2–3.0×.
- Recommended settings: NC-2, a 6–8 KB minimum, and two-byte rolling.

## The independent check (2026)

Gregoriadis, Balduf, Scheuermann and Pouwelse,
*Benchmarking Content-Defined Chunking Algorithms for Data Deduplication* (arXiv 2610.13704).

This paper benchmarks eight **base** algorithms, with no size limits and no normalization,
at target sizes from 512 B to 8 KiB.

- Rabin is the slowest at 195 MiB/s. Gear runs at 652 MiB/s.
  It is the fastest hash-based algorithm and the most accurate about mean chunk size.
- Raw deduplication ratios reward algorithms that quietly produce tiny chunks.
  Rabin produced chunks of about 100 B on a database dataset.
  Once each chunk is charged 64 B of metadata, that advantage disappears.
- AE was the most robust base algorithm, but its deduplication falls as its window grows with larger targets.
  The authors suggest Gear for larger chunk sizes.
- RAM is fast but breaks on low-entropy data such as zero-padded tar archives.
- The paper does not rank FastCDC itself, because FastCDC is Gear plus size limits plus normalization.
  Its results support Gear as the base.
  The FastCDC papers show that the size limits and normalization recover what plain Gear loses.

## Recommendation

Use FastCDC with normalized chunking (NC-2) and two-byte rolling. The reasons:

- It is the most widely deployed modern chunker.
  rdedup, Borg's `fastcdc` chunker and Xet's Gear chunker all use FastCDC or a Gear-based close relative.
- Both papers show deduplication equal to Rabin's, at several times Rabin's speed.
- Its parts can be built and tested separately.
  Two-byte rolling yields exactly the same cut points, so it can be added later as a pure optimization,
  with a test that the boundaries do not change.
- The Remote Execution API work and Buildbarn's `go-cdc` are moving in the same direction,
  which leaves room to interoperate later.

## Applying it to layers

Layers live in three places in Vamos's cache:

- the executor's container store,
- the content store, where the local export job writes an image's layers and manifest as blobs,
- the shared cache registry in remote execution, where workers push built layers tagged by image ID.

A rebuilt layer usually repeats most of its predecessor: the same packages, plus a few changed files and headers.
Chunking lets each of these stores keep, and each transfer send, only the chunks it lacks.

### Chunk the uncompressed tar stream

- **Cut chunks from the uncompressed layer, not the compressed blob.**
  In gzip output, a small change near the start alters every byte after it, so compressed blobs share almost no chunks.
  Vamos already identifies layers by their uncompressed digest (diffID),
  and the image ID is the config digest, which lists diffIDs.
  Chunking the uncompressed tar stream therefore leaves image IDs, action keys and cache tags unchanged.
- **Identity stays whole-layer.**
  Chunks are a storage and transfer detail.
  After reassembly, the layer is verified against its diffID, as `checkLayers` in `internal/run/pull.go` does today.
  Compression, if a destination needs it, is applied after reassembly.
  The compressed digest may then differ from an earlier push; this is harmless inside our cache,
  because cache entries are keyed by image ID.
- **Tar structure suits FastCDC.**
  Each entry is a 512-byte header followed by the file's content, padded with zeros to a 512-byte boundary.
  A changed header or file changes only the chunks around it, and the cut points resynchronize after it.
  Zero runs come from padding, sparse files and zero-filled images.
  The maximum chunk size bounds them; without it, the 2026 benchmark found that RAM and PCI
  produced chunks of tens to hundreds of KB on zero-padded tar archives.
  FastCDC's normalized chunking and its maximum keep sizes in range.
- **Plain stream chunking comes first, file-aware chunking later if measurements justify it.**
  Running FastCDC over the whole tar stream is simple and needs no knowledge of tar.
  A file-aware variant would always cut at entry boundaries and run CDC only inside large files.
  It could share file chunks with the content store's per-file blobs in `cache.Tree`,
  at the cost of parsing tar and handling hard links, whiteouts and xattrs.
  The `zstd:chunked` and eStargz layer formats, supported by containers/storage, are prior art for file-aware layers.

### Where chunks are kept

- **Locally:** the content store holds chunks as ordinary sha256 blobs,
  and a layer becomes a small chunk-list blob, which names its chunks in order, under its diffID.
  The export job writes the chunks the store lacks.
  Finish reassembles each layer when it reads an OCI layout.
- **Remotely:** the cache registry is a standard CNCF Distribution registry, and that should stay true.
  Chunks can be pushed as ordinary OCI blobs, with the chunk list as an OCI artifact manifest that references them,
  using only standard registry APIs.
  The alternative is to keep chunks in the coordinator's content store, but that adds load to the coordinator,
  which `scaling01.md` is trying to reduce.
  This choice is still open.
- **Container store:** buildah's storage keeps unpacked layers and is not chunked.
  Chunking applies where layers are exported, pushed, pulled or delivered.

## Design constraints

- **Parameters are fixed forever, or versioned.**
  Cut points depend on the Gear table, the masks and the sizes.
  Any change re-chunks everything, so the chunk list records a chunking-scheme identifier.
- **Chunk size.** The papers test only about 8 KB averages; production systems use 64 KiB (Xet) to about 1 MiB (restic).
  Layers run from megabytes to gigabytes, and each chunk costs metadata and, remotely, a registry request.
  Start near a 64 KiB average, with a 16 KiB minimum and a 256 KiB maximum.
  Larger targets need more mask bits, chosen by the same zero-padding rule as the 8 KB masks.
  This range is not covered by the papers and needs our own measurement.
- **Small layers skip chunking.** Below some threshold, for example twice the maximum chunk size, keep whole blobs.
- **Measure first.** Chunk successive builds of the example projects' images,
  and of a few real images with package-manager layers,
  and record the share of chunks already stored and the chunk count per layer.
  This sets the chunk size and shows whether file-aware chunking is worth its cost.
- **Keyed chunking is not needed** inside Vamos's trust boundary, but it is not a privacy control either.
  Two 2025 papers (IACR ePrint 2025/532 and 2025/558) recover the secret keys of the keyed chunkers
  in Borg, restic and Tarsnap.
  If chunk boundaries are ever exposed across tenants, do not rely on them to hide content.

## Sources

- A. Muthitacharoen, B. Chen, D. Mazières, *A Low-bandwidth Network File System*, SOSP 2001.
- W. Xia et al., *FastCDC: a Fast and Efficient Content-Defined Chunking Approach for Data Deduplication*,
  USENIX ATC 2016.
- W. Xia et al., *The Design of Fast Content-Defined Chunking for Data Deduplication Based Storage Systems*,
  IEEE TPDS 31(9), 2020. Reference code: `github.com/Borelset/destor`, `src/chunking`.
- M. Gregoriadis, L. Balduf, B. Scheuermann, J. Pouwelse,
  *Benchmarking Content-Defined Chunking Algorithms for Data Deduplication*, arXiv 2610.13704.
  Code: `github.com/mrd0ll4r/cdc-bench`.
- Remote Execution API chunking proposal: `bazelbuild/remote-apis` PR #282; Buildbarn `go-cdc`.
- Key-recovery attacks on keyed chunking: IACR ePrint 2025/532 and 2025/558.
