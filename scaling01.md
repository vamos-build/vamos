# Removing the coordinator as a bottleneck and single point of failure

The coordinator (see [remote-execution.md](docs/developer/remote-execution.md)) does four jobs,
and each causes a different problem:

| What the coordinator does | Why it limits us |
| --- | --- |
| **Carries data**: source tree uploads, the content store, worker event streams to clients | Bandwidth bottleneck |
| **Holds state**: journal, record store, prune generation, on one disk under a `flock` with `replicas: 1` | Single point of failure, and failover waits for the volume to reattach |
| **Schedules**: one `sched.Scheduler` per job, attempt sharing across jobs, fairness | CPU bottleneck. This is the hard part to spread out, because attempt sharing needs a global view of in-flight action keys |
| **Owns leases and fencing**: worker registrations and in-flight attempts | Every crash kills all running work |

That gives five ideas, cheapest first.

## 1. Take data off the coordinator

Store content blobs (source trees, graph blobs) as OCI blobs or artifacts in the cache registry we already run,
or optionally in an S3-compatible store.
The coordinator would give out digests and locations.
Clients upload directly, and workers fetch directly, the same way built layers already move.
This fits the rule that registries need no proprietary extensions.
Worker logs could go the same way: workers write log blobs and send pointers,
and the coordinator relays only a live tail.

This probably removes most of the real bottleneck.
It also shrinks the coordinator's state to small records, which makes ideas 3 and 4 much easier.

## 2. Let running work survive a coordinator restart

Today, when the coordinator restarts, workers' requests are refused,
so they kill their attempts and register again.
The alternative is a re-adoption window after startup.
The settling period that already blocks prune could serve.
During it, a worker registers again with its live attempts and lease tokens, and the new coordinator adopts them.

The fencing problem is smaller than it looks.
**Most build actions are content-addressed**: pushing the same layer by image ID twice does no harm.
Strict monotonic fencing only matters for external mutations: final pushes and Phase 2 tag writes.
So build actions could get a looser fence and a longer lease.
Pushes and publications would keep the strict fence and still fail on recovery, as they do now.
A restart would then cost a pause instead of lost work.

## 3. Active/passive high availability

Move the journal and record store into replicated storage.
Options are embedded Raft (hashicorp/raft with bbolt), etcd, or Postgres.
Choose the leader with a Kubernetes `Lease`.
Fencing tokens become the leader epoch, and workers reject assignments from an older epoch.
The single instance ID has to become "cluster ID plus epoch",
so a client retrying `Submit` against the new leader isn't rejected.

This fixes the single point of failure but not the bottleneck.
With idea 1 done, the replicated state is small and failover takes seconds.

## 4. Shard by job (scale out)

Any replica owns a whole job, so the scheduler runs unchanged per graph.
Workers register with all shards, or pull from a shared queue.
Fairness becomes approximate per shard, which is probably fine.
Two problems need solving:

- **Sharing work across shards.** Either accept occasional duplicate work,
  which is still correct because results are content-addressed
  and finished results still dedupe through the shared record store,
  or put in-flight claims on action keys in the shared store
  so a second job subscribes to the first one's result.
  Routing jobs by a consistent hash of the workspace would keep most sharing on one shard,
  since most sharing happens within one repository.
- **Prune.** It needs "no open jobs anywhere".
  That means a distributed barrier, or replacing stop-the-world prune with epoch-based mark-and-sweep.

## 5. Radical: no central scheduler

The client already runs `sched` locally.
Remotely, it could keep scheduling its own graph and use the coordinator only as a stateless dispatcher and queue,
plus a shared store for records and in-flight claims.
The coordinator would then scale horizontally and hold almost no state.
A client crash would lose only that client's build.
The costs: builds need a connected client (the grace period mostly covers this),
and fairness and tracing move to the client side.

## Recommendation

Do **1, then 2, then 3**.
That fixes the single point of failure and probably the bottleneck too, without a new scheduling model.
Go to 4 only if, after 1, the metrics show the coordinator's CPU or scheduler is still the limit.

Before committing, look at what is actually saturated today:
content bandwidth, the number of long-polls, journal fsyncs, or registry HEAD requests for cache checks.
The existing coordinator metrics should show this.
