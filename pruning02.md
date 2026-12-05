# Automating cache pruning

Schedule the existing `vamos prune` for quiet deployments.
For a busy shared coordinator, selective eviction driven by storage pressure could preserve warm caches
and reclaim space during builds.

| Option | How it would work | Tradeoff |
| --- | --- | --- |
| **Scheduled prune** | Run a user-level timer for each local store or a Kubernetes CronJob against the coordinator. Use a quiet window, prevent overlapping runs, and retry busy or settling refusals with bounded backoff. Alert if the window closes without a successful prune. | Works with today’s CLI. Each run clears the build cache and stored traces. A busy coordinator can keep refusing it. |
| **Prune under disk pressure** | Measure free space on the cache volume and trigger the existing prune below a configurable threshold. Add a cooldown and alert if space stays low. For clusters that rarely go idle, a maintenance mode could pause new admissions and let existing jobs finish through delivery. | Avoids calendar-driven cache wipes, but still forces a cold cache. Draining adds build admission delays. |
| **Budgeted eviction** | When a store crosses a high watermark, evict cold action results until it reaches a lower watermark. Reclaim blobs and image tags once no retained result or live operation references them. Give traces and tool caches their own retention policies. | Preserves hot results and can run in the background. Shared blobs and uploads that precede job submission need explicit protection, such as leases or pins. Age alone cannot establish that an artifact is safe to delete. |
| **Rotate and drain cache generations** | Send new builds to a new generation while existing clients and workers finish against the old one. Collect the old generation after its leases expire. | Fits a future multi-coordinator design. Rotation still cools the cache and can temporarily increase disk use, so it needs headroom. |

## Remote storage

Remote cleanup needs separate controls for three storage locations.
Coordinator prune clears build artifacts and deletes cached registry tags.
Registry garbage collection reclaims the underlying image bytes.
Worker container stores need their own policy, such as rotating idle workers with disposable disks
or running worker-local cleanup that protects active builds on persistent disks.
[Remote pruning](docs/user/reference/remote.md#remote-cache-pruning) ·
[Worker storage](docs/developer/remote-execution.md#kubernetes-deployment)

## Initial rollout

Automate scheduled prune and registry garbage collection, then track bytes reclaimed,
time since the last successful prune, and the drop in cache hit rate after each run.
Frequent busy refusals or costly rebuilds would make the case for budgeted eviction.
[Generation-fenced pruning](docs/developer/remote-execution.md#generation-fenced-pruning)
