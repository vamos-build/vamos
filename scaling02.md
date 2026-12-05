# Coordinator scalability and availability

The coordinator is a **single failure domain today**.
It’s also a plausible throughput bottleneck, especially when many short actions compete for workers.
Each assignment scans the pending queue and can repeatedly scan active attempts to compute per-build load.
That happens under the same mutex that renews worker leases.
On restart, the disk journal restores jobs, but workers fence their old attempts and builds walk the graph again,
reusing cached results where available.
[Worker pool](internal/coord/pool.go) ·
[Crash recovery](docs/developer/remote-execution.md#coordinator-crash-resilience)

| Option | What it buys | Tradeoff |
| --- | --- | --- |
| **Make dispatch cheaper** | Maintain running counts per build, index pending work by worker compatibility, and wake only eligible pollers. That reduces scheduling work and gives lease renewals less contention. | One coordinator still owns the fleet. |
| **Move blob traffic off the coordinator** | Let clients and workers upload and download directly from a shared content store. Large source transfers stop competing with scheduling and heartbeats for coordinator resources. | Direct uploads need digest verification and a cleanup scheme that respects build generations. |
| **Add a hot standby** | Keep one active coordinator and replicate job metadata and submission IDs. A standby takes over behind the same endpoint and resumes admitted builds. | Dispatch capacity stays bounded by one leader. Keeping running attempts alive across takeover also requires durable leases and worker reattachment. |
| **Shard by workspace** | Route each workspace to an independent coordinator and worker pool. Multiple shards dispatch in parallel, and a coordinator failure affects only its shard. | Busy workspaces can create hot shards. In-flight action sharing becomes shard-local, and each shard needs workers for the platforms it serves. |
| **Separate graph scheduling from worker dispatch** | Give each build a replaceable graph scheduler. Schedulers submit ready actions to durable queues keyed by worker compatibility, and workers claim them with leases. Both layers can scale independently. | This is the largest protocol change. It has to preserve action sharing, cancellation, native versus emulated routing, and fairness across builds. |

**Start with cheaper dispatch and fenced active/passive failover.**
That gives Vamos a path to more headroom and a shorter outage while keeping the existing graph scheduler.
Keep the logical coordinator identity stable for client retries,
and give each leader a separate, increasing term that the state store checks on writes.
Initially, reuse the existing recovery model in which builds resume from cached results
and interrupted publications fail explicitly.
Preserving live attempts can be a separate decision once there’s a measure of how much work failover discards.
[Client retries](docs/developer/remote-execution.md#client-connection-recovery) ·
[Worker lease fencing](docs/developer/remote-execution.md#leases-monotonic-fencing-and-retries) ·
[Fencing stale leaders](https://research.google.com/archive/chubby-osdi06.pdf#page=5)

The measurement that would change this recommendation is **assignment latency while compatible worker slots are idle**,
alongside lease expiry, journal sync latency, and blob traffic.
If queue latency climbs with idle slots, optimize dispatch first.
If blob traffic dominates, split out content storage first.
If the main cost is a fleet-wide outage, prioritize failover.
If the goal is parallel scheduling and smaller failure domains,
workspace sharding is the simpler next architecture to try.
