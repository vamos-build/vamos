// Package run executes actions with buildah and owns their container images: it is the local executor,
// and the runner that a worker's attempt executes with.
//
// # Invariants
//
// Execution is independent of the project filesystem and Starlark.
// Base images enter through resolve actions; target execution uses image IDs, the digests of configs, or scratch.
// Registries are reached as the executor's own environment says, through SystemContext; no client setting reaches it.
// Every image is located through its name in the cache repository, so the container store's own IDs stay within run;
// what a name names is checked to be the image, by its config's digest and layers, before it is used.
// A result names its image by ID and lists where its bytes are as cache.Locations, the store's name here,
// a pulled base's registry reference by digest too, at the pull-through cache when one mirrors its registry,
// and a built layer's reference in the cache repository once the runner has pushed it there, which it does before
// reporting, verifying the config digest, so that a result never names an artifact that isn't where it says.
// A runner whose store lacks an image fetches it from a registry location.
// Graph compatibility and action-cache compatibility are separate concerns.
// Scheduling belongs to sched: localRunner implements sched.Runner and sched.Checker, reads no graph and no record,
// and returns a sched.Report, which sched.Sharing records once the artifact is published.
//
// # Lifecycle
//
// Local implements api.Executor: Submit refuses a graph it can't run, then starts it as a job in sched.Jobs,
// whose retained events watchers read from any position and whose terminal event carries its outcome.
// A job opens storage lazily and hands the graph to a sched.Scheduler, one target at a time, which resolves pulls
// first, then walks targets in dependency order, computing each one's key and looking its result up.
// A pull whose tag record, or pin's record, holds a complete instance for its platform resolves without the runner;
// a pinned pull's runner takes the index or image the lockfile pins, as the tag's, and its failure names the pin.
// A result is reused once the checker confirms its artifacts are in the container store; otherwise the runner
// executes the action: it builds a temporary container, captures its log, publishes the artifact and reports it.
// Task containers are discarded; layer images outlive the job in storage.
// Where emulation needs permission, a target whose commands would run emulated fails before running without it;
// the local executor doesn't require it, pending the decision that sched.Options.OptIn records.
// A standalone build of a graph that mounts tool caches checks its request's workspace name, which chooses its
// caches, as it reads the graph, with graph.CheckWorkspaceName, and fails before anything runs if it breaks the rules
// of a name, or is empty without api.GraphRequest.NoToolCaches; Local.ServeAsCoordinator, which vamos coordinator
// --local sets, skips that check and gives every attempt empty caches, since its clients' workspaces are their own.
// A worker's attempt keeps the workspace's caches only under the AttemptInput.ToolCacheRoot its worker chose, and only
// for a request whose workspace name passes graph.CheckWorkspaceName; any other gets empty caches rather than a
// failure, since the coordinator checks no names and doesn't know which of its workers keep caches.
// Delivery follows successful execution.
//
// # Changes
//
// submitPush and submitExport in executor.go make pushes and exports jobs: a push copies from the container store
// to a registry, and an export publishes an image's blobs to the content store for the client to deliver;
// a task's export needs the content store alone.
// submitPublish in publish.go makes a publication a job: it uploads each image by digest, one at a time,
// since they share the host's network, then, only once every upload has succeeded,
// writes every tag with tagAll, attempting each. Submit refuses results whose image IDs aren't image IDs.
// localRunner in runner.go executes actions with buildah: result checks, base materialization from a location,
// the push of a built layer to the cache repository, target cleanup and file transfer.
// attempt.go is the worker's subprocess: Attempt reads an AttemptInput, runs the action or push with a localRunner
// whose content store is the coordinator's over HTTP, and prints AttemptLines, the report last; RemoveAttempt and
// LeftoverAttempts clean up the containers named for attempts, vamos-attempt-<id>, after a kill or a crash.
// pull.go resolves tags, completes tag instances, maps a registry to its pull-through cache in mirror, and supplies
// platform contexts.
// toolcache.go lends a target's tool caches to its run() steps: openToolCaches gives each the workspace's directory
// in the build cache, or the worker's root for the attempt, for the environment that sched.Request.CacheEnvironments
// names for it, failing the attempt before its steps if it names none, which persistentToolCache makes on first use,
// putting back a missing data directory with RENAME_NOREPLACE, or, for a runner without a root, a local
// coordinator's or a request that asks, an empty one of the attempt's own in its container's directory, which delete
// removes before the container; a cache whose data can't be put back is given empty, and logged through logf.
// A result's provenance records each cache's label, whether it was given empty, and the environment of a workspace's
// cache, as environmentRecord gives it.
// resolveIn follows a cache path in the container as the container would; beforeSteps, beforeRun and
// afterSteps hold each cache to the empty directory it resolved to, refusing what buildah mounts or binds, the
// working directory, secrets, volumes and add() destinations overlapping or passing through one, and beforeRun bind-
// mounts each as a specs.Mount, never a RunMounts entry, which buildah would make an overlay it discards.
// step.go applies action steps; a run() step's secrets become buildah secret mounts, their values written to files
// that only this process reads and removed after the step, which buildah copies outside the image's root filesystem.
// Local.prune, under the build cache's exclusive lock, also renames a standalone executor's tool-caches/ aside, counts
// its caches, one for each environment and any that an earlier version left, and, once the lock is shared again,
// deletes it and any tool-caches.trash-* an earlier prune left; a local coordinator's prune leaves both.
// A prune that loses the lock ends the process, through lostLock, saying what it did.
// Local.traced runs each job but a prune under sched.ForJob and stores its manifest before the outcome is returned;
// localRunner.Run reports the run that made a result as sched.Report.Ran.
// Copies go through transfer.Image, which traces them; inspect export, sendResult and layoutIndexFrom
// before changing transports or signature policy.
package run
