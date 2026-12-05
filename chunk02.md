# Content-defined chunking for Vamos

FastCDC 2020 is a sound starting point for reducing remote transfers of large Vamos artifacts.
Successive builds can produce blobs with different SHA-256 digests that still share most of their bytes.
Content-defined chunking lets clients and workers reuse chunks from earlier blobs even when edits shift their offsets.

## From LBFS to FastCDC

LBFS chose boundaries by testing a Rabin fingerprint over a sliding 48-byte window.
After an insertion or deletion, the window can find the same boundaries in the unchanged data that follows.
Minimum and maximum sizes bound the cost of unusually small or large chunks.
[Muthitacharoen et al., 2001, §§3.1.1–3.1.2](2001-muthitacharoen.pdf)

FastCDC uses the cheaper Gear rolling hash and skips scanning below the minimum chunk size.
It makes cuts less likely before the target size and more likely after it, which tightens the size distribution
and recovers some of the deduplication lost by skipping early cuts.
The 2020 version processes two bytes per loop iteration while testing both candidate positions.
Xia et al. measured 30–40% faster chunking than the one-byte loop with the same cut points.
[Xia et al., 2016, §4](2016-xia.pdf) · [Xia et al., 2020, §§3.5–3.7](2020-xia.pdf)

## Evidence for build artifacts

Bazel and BuildBuddy use FastCDC 2020 to transfer only missing chunks of large build outputs.
Across 50 commits of its own repository, BuildBuddy measured about 40% fewer uploaded bytes
and a 40% smaller disk cache.
The Remote Execution API recommends a 512 KiB target with normalization level 2,
giving a 128 KiB minimum and a 2 MiB maximum.
It also provides test vectors and links to a Go implementation.
[BuildBuddy benchmark][buildbuddy] · [Remote Execution API][reapi] · [Go implementation][go]

Gregoriadis et al. found Asymmetric Extremum (AE) the best-balanced base boundary rule on their backup workloads
after correcting a formula that yielded chunks 13–39% smaller than intended.
Their study isolates the boundary rule from size limits and normalization.
It gives Vamos a candidate for comparison with the full FastCDC configuration on build artifacts.
[Gregoriadis et al., 2026](2026-gregoriadis.pdf)

## What to measure in Vamos

Start with the REAPI parameters as a benchmark baseline for large blobs.
Use the whole-blob SHA-256 digest as the content address and verify reconstructed bytes against it.
Compare whole-blob transfers with chunked transfers across successive builds of the same targets.
Measure bytes sent, end-to-end transfer time, and the CPU and metadata costs of chunking.
Include executables and archive outputs in both compressed and uncompressed forms where available,
since recompression can change bytes far beyond the original edit.
[Vamos storage and identity](docs/developer/storage.md) · [BuildBuddy benchmark][buildbuddy]

[buildbuddy]: https://www.buildbuddy.io/blog/content-defined-chunking/
[go]: https://github.com/buildbuddy-io/fastcdc2020
[reapi]: https://github.com/bazelbuild/remote-apis/blob/main/build/bazel/remote/execution/v2/remote_execution.proto
