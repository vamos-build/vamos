# Content-Defined Chunking with FastCDC (2016 + 2020) for Vamos

## Why content-defined chunking

Fixed-size chunking (FSC) splits files at fixed byte offsets, so inserting or deleting a single byte shifts every downstream boundary and destroys deduplication across versions. Content-defined chunking (CDC), introduced in LBFS (*Muthitacharoen et al., SOSP 2001*), places chunk boundaries based on file contents rather than offsets: a sliding window computes a rolling hash over each byte position, and a boundary (*breakpoint*) is declared when the hash matches a mask. Edits only affect the chunks immediately surrounding the change, while unchanged regions keep their boundaries and hashes.

LBFS used Rabin fingerprints (48-byte window, 8 KiB expected chunk size, 2 KiB min, 64 KiB max). Rabin achieves strong deduplication, but polynomial arithmetic per byte is CPU-intensive (~34 instructions/byte) and raw hash-based chunking produces an exponential chunk-size distribution with heavy tails.

## FastCDC (Xia et al., USENIX ATC 2016 & IEEE TPDS 2020)

FastCDC replaces Rabin with a composite of five techniques that preserve LBFS-grade deduplication while running ~10–12× faster (down to ~3–5 instructions/byte):

1. **Gear rolling hash.**
   Uses a predefined table of 256 random 64-bit integers and updates the rolling fingerprint with a single shift, lookup, and add:
   ```text
   fp = (fp << 1) + Gear[src[i]]
   ```
   Base Gear alone is ~3× faster than Rabin (~13 vs. ~34 instructions/byte).

2. **Zero-padded, simplified hash judgment.**
   - *Zero padding:* Contiguous mask bits in Gear (e.g., 13 bits for an 8 KiB average) only span a 13-byte sliding window, increasing spurious cut-points. Padding zero bits into the mask (e.g., 35 zero bits for 13 `1`-bits) stretches the effective window back to 48 bytes without extra hashing work.
   - *Zero comparison:* Testing `!(fp & Mask)` instead of `fp % D == r` removes the threshold register and comparison. (Unlike Rabin, Gear does not produce excessive zero hashes.)

3. **Sub-minimum cut-point skipping.**
   Instead of hashing every byte and suppressing breakpoints below `MinSize`, FastCDC jumps straight to `i = MinSize` at the start of each chunk. Skipping eliminates hashing over the skipped prefix (speedup $\approx 1 + \text{MinSize}/\text{AvgSize}$), though on its own it hurts deduplication because genuine cut-points inside the skipped region are missed.

4. **Normalized chunking (NC).**
   Splits the scan at `NormalSize` using two masks:
   - Before `NormalSize`: **`MaskS`** with *more* `1`-bits (harder to match), suppressing small chunks.
   - At/after `NormalSize`: **`MaskL`** with *fewer* `1`-bits (easier to match), cutting long chunks sooner.

   NC level 2—e.g., `(15, 11)` mask bits for an 8 KiB target—is the empirical sweet spot. It clusters chunk sizes near `NormalSize` so very few chunks would have fallen below `MinSize`, allowing `MinSize` to be raised (e.g., 4–6 KiB) for faster skipping without sacrificing deduplication ratio.

5. **Rolling two bytes each time (2020 extension).**
   Pre-computes a second table `Gear_ls[b] = Gear[b] << 1` and shifted masks `Mask_ls = Mask << 1`. Each loop iteration shifts once (`fp = (fp << 2) + Gear_ls[src[2*i]]`), checks the even byte against `Mask_ls`, then adds `Gear[src[2*i+1]]` and checks the odd byte against `Mask`. This produces **bit-for-bit identical** chunk boundaries while cutting one shift per two bytes, adding another **30–50% speedup**.

### Reference algorithm (2020 recommended `FC'-v2` structure, 8 KiB target)

```text
MaskS    = 0x0000d9f003530000  // 15 '1'-bits (NC-2, stricter below NormalSize)
MaskL    = 0x0000d90003530000  // 11 '1'-bits (NC-2, looser above NormalSize)
MaskS_ls = MaskS << 1
MaskL_ls = MaskL << 1
Gear_ls[b] = Gear[b] << 1      // for all b in 0..255

// MinSize = 6 KiB (or 2–4 KiB), NormalSize = 8 KiB, MaxSize = 64 KiB
// If remaining length n <= MinSize: return n.
// Clamp n to MaxSize; clamp NormalSize to n.
// Start at i = MinSize, fp = 0:
//   Loop 1 (i < NormalSize): roll 2 bytes at a time, check MaskS_ls (even) and MaskS (odd).
//   Loop 2 (i < n):          roll 2 bytes at a time, check MaskL_ls (even) and MaskL (odd).
// Return n if no cut-point found before MaxSize.
```

*(Note: when `MinSize` and `NormalSize` are even, the 2-byte loop handles the bulk cleanly with a single-byte tail check if `n` is odd.)*

## Why it fits Vamos (and how it holds up in 2026 benchmarks)

Independent modular benchmarking (*Gregoriadis et al., 2026*) isolates base cut-point rules from high-level layers across realistic workloads (`WEB`, `DB`, `VMB`, `CODE`) and confirms why FastCDC is a safe engineering choice:

- **Gear is the strongest hash-based base algorithm:** ~3.3× faster than Rabin and ~2× faster than Buzhash, with far better mean chunk-size calibration on structured/compressible data (where Rabin silently collapses to ~100 B chunks and blows up metadata overhead).
- **Scales cleanly to larger chunk sizes:** Hashless **AE** (Asymmetric Extremum) is the most balanced *base* algorithm at small targets (512 B–8 KiB), but AE scales its horizon linearly with target size, causing deduplication to degrade at larger chunk sizes. Gear-based FastCDC does not have this scaling-window issue—important for Vamos if chunks are tuned larger (e.g., 16–64 KiB or more) to keep content-store object counts, index metadata, and direct-transfer RPC overhead low.
- **Avoids low-entropy blowups seen in RAM/PCI:** Unlike RAM (which can balloon to 300+ KiB chunks on zero-padded archives and collapse storage savings to ~1%), Gear + `MaxSize` + normalized chunking degrades gracefully.
- **Simple, deterministic, and widely deployed:** The core implementation is ~50 lines of code with no external dependencies, easy to keep bit-exact across clients and workers, and battle-tested in production systems (e.g., Hugging Face Xet, Rdedup, Kopia, Plakar).

## Practical notes for Vamos

- **Chunk size vs. overhead:** Larger average chunks (e.g., 16–64 KiB, rather than LBFS's 8 KiB) reduce per-chunk metadata, index size, and object-store request overhead (relevant for Phase 2 direct content-store access), at a modest trade-off in fine-grained deduplication. Masks scale directly by adding/removing `1`-bits while keeping zero-padding spread across ~48 bits.
- **Small-file bypass:** As in LBFS (which writes ≤ 8 KiB files directly without chunking), files at or below `MinSize` (or a small threshold) should be stored as a single blob without chunking overhead.
- **Fixed parameters & versioning:** The `Gear` table, masks, `MinSize`, `NormalSize`, and `MaxSize` are part of the chunking contract—fix them as constants and tie any change to a format/protocol version bump.
- **Low-entropy / runs of zeros:** Like Rabin, Gear will hit `MaxSize` on long runs of identical bytes; standard transport/storage compression (e.g., zstd) handles those chunks cheaply.

## References

- Muthitacharoen, Chen, Mazières (2001). *A Low-bandwidth Network File System* (SOSP '01). [2001-muthitacharoen.pdf](2001-muthitacharoen.pdf)
- Xia et al. (2016). *FastCDC: a Fast and Efficient Content-Defined Chunking Approach for Data Deduplication* (USENIX ATC '16). [2016-xia.pdf](2016-xia.pdf)
- Xia et al. (2020). *The Design of Fast Content-Defined Chunking for Data Deduplication Based Storage Systems* (IEEE TPDS '20). [2020-xia.pdf](2020-xia.pdf)
- Gregoriadis, Balduf, Scheuermann, Pouwelse (2026). *Benchmarking Content-Defined Chunking Algorithms for Data Deduplication* (arXiv:2610.13704). [2026-gregoriadis.pdf](2026-gregoriadis.pdf)
