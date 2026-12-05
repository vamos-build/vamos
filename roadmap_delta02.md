# Roadmap delta 02 — Split phase 2

Split [phase 2 of the roadmap](roadmap.md#phase-2-direct-access-to-the-content-store) into three steps.
Cache records and blob bytes share one key-value store.
The job database owns job tracking and durable leases.

| Step | What ships |
| --- | --- |
| **2a. Move cache records to KV** | Move action results, tag and pin records, and target history. The coordinator continues to serve blob bytes from their current location. |
| **2b. Move blob bytes to KV and enable direct transfers** | Store small blobs whole and large blobs as chunks with manifests. Clients and workers transfer bytes directly. Keep whole-object digests stable and publish chunks before exposing a manifest that references them. |
| **2c. Enable remote mark-and-sweep** | Evict cold action results and reclaim objects and chunks unreachable from retained records, live jobs and attempts, upload sessions, and delivery pins. |

Phase 2b implements the [upload-to-job handoff](design-phase1.md#roots) and records the references that phase 2c will use.
Upload sessions protect chunks while they are arriving, before a complete manifest exists.
Automatic remote deletion can wait until phase 2c if the rollout budgets for the retained data.
