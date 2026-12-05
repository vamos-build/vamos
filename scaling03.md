# Scaling and Removing the Coordinator Single Point of Failure

In [`docs/developer/remote-execution.md`](docs/developer/remote-execution.md#L23), the single `vamos coordinator` process currently bundles **five** distinct responsibilities on one node with a single RWO volume:

1. **Data plane** — `cache.ContentStore` (source trees, graphs, task outputs, logs, traces) proxied through coordinator HTTP to local disk.
2. **Metadata plane** — `cache.RecordStore` (action results, tag records, target history, generation/cache epoch) on local disk + cache-registry hit checks.
3. **Job orchestration & streaming** — `sched.Jobs`, `sched.Scheduler` graph walks, disk journal (`jobs/<id>.json` + `instance` lock), and in-memory `Watch` event ring buffers.
4. **Worker pool & attempt sharing** — `sched.Sharing` (in-flight dedup by action key), fairness queueing, platform routing, leases, and monotonic fencing.
5. **Global pruning** — stop-the-world, generation-fenced `Prune` requiring zero open jobs and zero live attempts.

Separating these responsibilities allows tackling the **bottleneck** and the **single point of failure (SPOF)** independently or incrementally.

---

## 1. Decouple the Data & Metadata Planes First (Biggest Bottleneck Win)

Even with a single coordinator, moving bulk bytes and durable state off the coordinator's disk removes the primary I/O bottleneck and unlocks every HA design below.

- **Bypass the coordinator for `ContentStore` (direct-to-object-store)**
  - `cache.ContentStore` ([`internal/cache/doc.go`](internal/cache/doc.go)) is already a clean digest-addressed interface.
  - Back it with S3/GCS/MinIO (or the existing OCI cache registry via OCI blob uploads), and let clients and workers read/write blobs directly (or via short-lived presigned URLs issued by the coordinator).
  - The coordinator becomes pure control-plane JSON traffic.
- **Externalize `RecordStore`**
  - `ActionResult` and `TagRecord` are already last-write-wins, and `History` is append/merge. Moving them from `cache.Directory` to Postgres, Redis/Valkey, or DynamoDB/object storage removes the local `flock` and RWO PVC dependency.
- **Reduce coordinator ↔ cache-registry chatter**
  - Today `coord.checker` verifies every cached layer tag against the cache registry. A short-TTL positive/negative cache—or letting workers treat a vanished layer tag as a lazy cache miss and re-run—keeps the coordinator off the registry hot path.

---

## 2. Ways to Eliminate the Coordinator SPOF (and Scale the Control Plane)

### Option A: Active-Passive HA + Lease Re-adoption (Lowest Complexity)

- Keep one active coordinator for scheduling/sharing, backed by external `ContentStore`, `RecordStore`, and a shared job journal (e.g., Postgres or etcd), with leader election (Kubernetes `Lease` or DB advisory lock).
- Standby replicas sit warm—no waiting for Kubernetes `StatefulSet` pod termination + RWO volume detach/reattach.
- **Key upgrade to crash resilience** ([`docs/developer/remote-execution.md`](docs/developer/remote-execution.md#L585-L619)): today, a restart loses worker registrations and kills all in-flight attempts. If the new leader enters a brief **re-adoption window** on startup where workers re-register *with their currently running attempt IDs and action keys*, the leader can rebuild `sched.Sharing` and `coord.pool` without throwing away long-running builds.
- **Pros**: Minimal changes to `sched.Scheduler`, `sched.Sharing`, and fairness; eliminates SPOF and slow PVC failover.
- **Cons**: Control plane still scales vertically only.

### Option B: Active-Active Stateless Coordinators over a Shared Queue/DB

- Run `N` `vamos coordinator` replicas behind a load balancer; move all mutable state out of process memory:
  - **Jobs & `Watch` streams**: stored in Postgres/NATS JetStream/Redis Streams so a client can reconnect `Watch(job, pos)` to *any* replica without sticky `instance ID` failures.
  - **Worker pool & leases**: backed by a durable queue (`SELECT ... FOR UPDATE SKIP LOCKED` in Postgres, or NATS/Redis) with DB-generated monotonic fencing tokens for `Report`.
  - **Distributed `sched.Sharing`**: an `in_flight(action_key)` row/key with a lease TTL and pub/sub channel for live output fan-out to attached jobs on other replicas.
- **Pros**: True active-active HA, zero-downtime rolling upgrades, horizontal scaling of client connections and graph walks.
- **Cons**: Adds a stateful infrastructure dependency (Postgres/NATS) and turns in-memory fairness/demand checks into DB queries or leases.

### Option C: Client-Driven Scheduling + Stateless Execution Service (REAPI / Buildbarn Style)

- Today, `sched.Scheduler` already runs in-process on the client for local builds ([`internal/sched/doc.go`](internal/sched/doc.go)). Move graph walking **back to the client** for remote builds too.
- Replace the monolithic coordinator with three independently scalable, mostly stateless services:
  1. **CAS** (`ContentStore` — S3/object store or CAS proxy)
  2. **Action Cache** (`RecordStore` — DB/KV)
  3. **Action Scheduler / Worker Pool** (receives individual `sched.Request`s by action key, deduplicates in flight, dispatches to matching platform workers, streams events)
- **Pros**: Completely eliminates coordinator job journals, event ring buffers, `instance ID`, and demand grace periods; graph walking scales naturally with the number of clients.
- **Cons**: Client disconnect stops dispatching new targets (less suited for detached/fire-and-forget builds unless CI runs the client), requires clients to have read/write access to CAS/AC, and cross-build fairness is harder without a central build-level view.

### Option D: Sharded Coordinators (by Platform Pool or Action Key)

- **Shard by platform pool**: run one coordinator per target architecture (`linux/amd64`, `linux/arm64`) with a thin stateless router, or let a build's coordinator dispatch foreign-platform actions to peer coordinators.
- **Shard by action key (consistent hashing)**: any coordinator can accept a `Submit` and walk the graph, but `sched.Sharing` and worker dispatch for action key `K` route to the shard owning `hash(K)`.
- **Pros**: Scales throughput and keeps in-memory `sched.Sharing` / fairness fast without a heavy central broker.
- **Cons**: Still needs failover per shard (e.g., combining with Option A or Raft/etcd) and adds routing complexity.

---

## 3. Revisit `Prune` (Hidden Blocker to Multi-Coordinator & High Concurrency)

Generation-fenced pruning ([`docs/developer/remote-execution.md`](docs/developer/remote-execution.md#L444-L488)) currently refuses to run unless **zero jobs are open and zero attempts are live**. On a busy or multi-coordinator cluster, that idle window may never happen, and coordinating global quiescence across replicas is fragile.

Two ways to remove that bottleneck:

- **Epoch draining (blue/green generations)**: `Prune` immediately advances `generation` to `g+1` without waiting for idle. New builds use `g+1` (and a new `CacheEpoch` / prefix); in-flight builds finish on `g`. Once active leases on `g` reach 0, a background sweeper deletes `g`'s records, blobs, and unreferenced registry tags.
- **Continuous TTL / LRU GC**: Track `last_accessed` on cache hits (probabilistically or batched) and let a background GC process delete records/blobs/tags untouched for longer than a retention window (`> max build duration`), eliminating stop-the-world prunes altogether.

---

## Suggested Progression

To evolve incrementally rather than rewriting remote execution in one jump:

1. **Externalize `ContentStore` + `RecordStore`** — solves the data bottleneck immediately.
2. **Add Active-Passive HA with worker lease re-adoption (Option A)** — solves the SPOF with minimal protocol churn.
3. **Replace stop-the-world `Prune` with epoch draining or TTL GC** — removes the global synchronization point.
4. **Choose between Active-Active coordinators (Option B) and Client-driven scheduling (Option C)** depending on whether detached/resumable server-side jobs or maximum horizontal scale is the higher priority.
