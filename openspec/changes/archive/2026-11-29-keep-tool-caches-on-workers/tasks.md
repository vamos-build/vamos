# Tasks

## 1. Carry what a caching worker needs

- [x] 1.1 Encode `sched.Request.CacheEnvironments` as `json:"cache_environments,omitempty"`,
      updating its comment and `internal/sched/doc.go`'s note that it is never encoded.
      Verify by extending `TestSchedulerCacheEnvironments`, or a `sched` test beside it,
      to check that a request with environments survives a JSON round trip and that its action's key is unchanged,
      and update the existing tests that require the map to be left out.
- [x] 1.2 Set `sched.Options.NoToolCaches` from `req.NoToolCaches` in `coord`'s `Coordinator.run`, updating its comment.
      Verify with a `coord` test that a request's `NoToolCaches` reaches its assignments, both true and false.
- [x] 1.3 Give `cache.RecordStore` `CacheEpoch`, returning the current generation with a random ID made for it,
      which `Directory` keeps in a directory named for it,
      published by renaming a filled temporary directory so that two handles agree;
      the memory store keeps one in memory.
      Verify with `cache` tests that a directory's epoch survives reopening,
      that two handles opening a new directory at once read one epoch and leave no temporary directory,
      that an epoch directory whose ID is missing or malformed returns `ErrNoCacheEpoch` and is left alone,
      even with two handles finding it at once, while one whose files a concurrent prune removed starts over instead,
      that both handles agree on the new epoch after a prune,
      that the record directory is flushed before an ID is returned,
      that a same-generation `ENOENT` that persists returns `ErrNoCacheEpoch` after a few tries,
      that a crash's leftover temporary directory of an earlier generation is removed
      while two handles racing to make the current one both succeed,
      that a creator paused while a prune and a newer creator remove its files starts over and succeeds,
      that clearing results gives a new one,
      that a whole directory restored to an earlier generation and then pruned gives a new one,
      that a generation moving while an epoch is made starts over, that a generation advanced without it,
      as an earlier release's prune does, gives a new one, that a new directory's differs,
      that a brief `ENOSPC` returns `ErrNoCacheEpoch` and the next call succeeds,
      that an existing epoch found across a prune is re-checked and replaced,
      that an unreadable generation is an error of its own
      while an epoch that can't be made returns the confirmed generation with `ErrNoCacheEpoch`,
      and that both record stores pass the shared cases.
- [x] 1.4 Give `remote.Assignment` and `remote.Registration` a `CacheEpoch`, the assignment's filled in `coord`'s pool,
      with its body encoded right after `pick`, outside the pool's lock, and those bytes sent,
      which changes `remote.Workers.NextAssignment` to return the encoded body and the handler to write it
      as it is rather than encode it again,
      and the registration's read before `pool.Register` takes the lock and left out when the read fails,
      with the epoch read beside the generation when any attempt is made, and left empty when it can't be read.
      Verify with a `coord` test that an assignment carries the epoch its attempt was made in, that a prune changes it,
      and that an epoch that can't be read leaves the assignment without one and the build succeeding,
      and that an assignment that would cross the 16 MiB limit with its cache metadata is sent without its environments
      but with its epoch,
      and one that the epoch alone pushes over, starting from an assignment exactly at today's limit,
      without the epoch too, from a copy that leaves the shared request unchanged, encoded outside the pool's lock,
      and that assignments of exactly `MaxJSONBody` and one byte over, counting the trailing newline,
      behave as the design says through the worker's HTTP client,
      that one too large even without them fails its attempt
      while another attempt on the same worker runs once and the worker keeps polling under the same registration,
      that a push's assignment carries the epoch, that an encode held past a short lease,
      and a poll or a build cancelled during it, leave slots and delivery right,
      that a registration carries the current epoch, read without the pool's lock held,
      and still succeeds without one when the read fails,
      that an unreadable generation fails the attempt while an epoch that can't be made sends none,
      and that the attempt's generation keeps the coordinator's convention of one more than the store's count.
- [x] 1.5 Give `run.AttemptInput` `ToolCacheRoot`, left empty by the worker for now.
      Verify by extending the existing test of the attempt's input to round-trip it, with the request's environments,
      and with `scripts/check`.

## 2. Workers keep tool caches behind `--tool-caches`

- [x] 2.1 Add `vamos worker --tool-caches` in `internal/cli/cli.go` and `worker.Config.ToolCaches`.
      Verify with `vamos worker --help` listing it, and `docs/user/reference/cli/worker.md` describing it,
      including what turning it on trusts.
- [x] 2.2 In `run.Attempt`,
      set the runner's `toolCacheRoot` to `AttemptInput.ToolCacheRoot`
      when it is set and the request's workspace passes `graph.CheckWorkspaceName`.
      Verify with a `run` test that a request with an invalid or empty workspace name gets empty caches,
      and one with a valid name keeps them under the root.
      In `persistentToolCache`,
      make a missing `data` in a temporary directory and rename it into place with `RENAME_NOREPLACE`,
      on that repair path only, leaving a cache's first creation as it is, losing to one already there;
      verify with a `run` test that a refused repair, `EINVAL` or `ENOSYS`,
      gives that mount a temporary directory recorded as given empty,
      injected on an attempt's second mount so that the first stays warm,
      logs its errno and leaves no temporary directory, and a `run` test of two concurrent attempts,
      in separate processes, finding `data` missing, the first holding its empty `data` open,
      both ending in the directory of one inode, which a marker written by one shows to the other.
- [x] 2.3 In `Worker.work`, before `start`,
      choose each request's `ToolCacheRoot` under `worker-tool-caches/<digest(graph root)>/` in memory by the rules of
      the design,
      and add the worker's cleanup loop, started by `Run`, with the graph root resolved in `Run` before registering,
      created if missing, made absolute, cleaned and resolved,
      and both `cacheDir` and the digest taken from the resolved path.
      Verify with a `worker` Go test, without buildah,
      that reads the attempt input each assignment's subprocess gets: two epochs in turn;
      a restored store's earlier epoch, while held and after the worker has moved on;
      a mountless assignment creating nothing;
      an epoch that isn't 32 lowercase hex digits, `..` among them, getting empty caches and moving nothing;
      an attempt of an older epoch ending and waking an idle cleanup loop;
      an assignment of an epoch reserved by a rename held mid-way, as after a restore,
      getting empty caches and its tree made fresh after;
      a new epoch appearing between the listing and a rename, and not renamed; the cleanup loop stopping with `Run`;
      a goroutine of an earlier assignment held until a later one is chosen,
      the later tree left intact and the earlier attempt's epoch pinned from the moment it was chosen;
      renames failing as on a full disk, deleted in place while an assignment of that epoch gets empty caches;
      a failed delete keeping its reservation until a retry finishes it,
      a restore making that epoch current while its retry is held, its assignment getting empty caches,
      and then the retry finishing and persistent caching resuming;
      an epoch a running attempt uses, a fenced one included, kept until that attempt ends,
      and kept while a stuck kill leaves its cgroup subtree populated,
      the timer running until it empties and releasing the pin;
      a mountless attempt pinning nothing;
      a pin whose kill write failed retried on the timer,
      and one whose processes have exited but whose subtree keeps an empty child cgroup removed bottom up and released;
      a full worker that only a healthy peer's builds pass by setting aside its old caches once restarted,
      from its registration's epoch with no assignment at all;
      an unpinned attempt's cgroup whose removal failed retried and removed once handed off,
      while a second attempt creating or using its own cgroup is left alone,
      and an earlier run's leftover with an empty child removed bottom up;
      an attempt whose cgroup couldn't be made, or whose lease was lost before it ran,
      releasing its pin when its goroutine ends;
      a cgroup listing that fails, and a subtree whose only processes are in descendants, blocking set-aside;
      a restart after an in-place delete removed `data` but left its directory,
      and a restore of that epoch publishing a fresh tree;
      a request whose environments were dropped for size getting empty caches while its epoch still retires the old one;
      a push as the first assignment of a fresh `Run` over an old epoch's tree, its registration carrying no epoch,
      the old directory surviving registration and disappearing after the push;
      a rescan after a failed listing never counting the current run's cgroups, one being created included,
      killing only a real leftover present beside them and resuming once it is gone, and logging while blocked;
      a restart whose earlier run's cgroup subtree is still populated setting nothing aside, logging while it does,
      and resuming once a recheck finds it empty;
      a graph root missing at start, created with mode 0700,
      and one that can't be resolved turning caching off with a log,
      and one reached through a symbolic link under another parent;
      slow listing and deleting not holding the assignment loop;
      no epoch, against a coordinator fixture that sends none, over two distinct attempts,
      and an older worker's assignment decoding with the new fields;
      two workers, each with its own cgroup root, whose graph roots share a parent keeping apart,
      neither deleting the other's trash;
      and trash left by a killed delete removed on start.
- [x] 2.4 Add feature steps for a coordinator whose worker is started with arguments of its own,
      and point the step that sends a graph request without a workspace name at a coordinator,
      extending its helper to capture the step's output while keeping its standalone scenario.
      Keep "A remote build gives every cache empty" with its worker started without `--tool-caches`,
      updating `TestRemote_AWorkerGivesEveryToolCacheEmpty`'s comment to say so,
      and add the scenarios of "A worker started with --tool-caches keeps each workspace's caches",
      "A worker gives a request without a valid workspace name empty caches",
      "A worker keeps a cache apart for each environment" and "A worker's provenance names the environment's image",
      and a probe of two workspaces on one worker keeping apart,
      with distinct inputs and checks that each step ran rather than replayed;
      and, before the prune scenarios, a marker surviving an ordinary restart of the worker on the same stores.
      Read each worker's provenance from the coordinator's record store,
      comparing the environment with the exact image digest,
      and run two distinct builds in each pairing of a new worker or coordinator with an old one, checking success,
      empty mounts and provenance.
      Verify with `go test ./internal/features -run 'TestRemote|TestToolCache'` passing with buildah.
- [x] 2.5 Update `docs/user/reference/build/tool-cache.md` (which executors keep caches, per-worker scope,
      the trust statement, and that a clean build joining another's attempt gets its result),
      `docs/design/storage.md` and `docs/design/remote-execution.md` (the worker's cache layout,
      epochs and mixed releases), and `internal/run/doc.go`, `internal/worker/doc.go`, `internal/cache/doc.go`.
      Verify with `scripts/check`'s markdownlint and `go doc` of the packages.

## 3. A coordinator's prune reaches workers' caches

- [x] 3.1 Drop the tool-cache count from the coordinator branch of the CLI's prune report,
      which `vamos coordinator --local` shares.
      Verify with the existing coordinator prune scenarios,
      and the local coordinator's in `tool_caches_test.go` that expects `0 tool caches`, updated to the new line.
- [x] 3.2 Add feature steps to stop the scenario's worker and start it again on the same stores,
      and the scenarios of "A coordinator's prune gives workers' caches empty",
      including a third build that sees only what was written after the prune, and,
      for the worker stopped through the prune, a third build that sees the second's marker,
      showing it keeps caches again.
      Verify with `go test ./internal/features -run 'TestToolCaches_ACoordinatorsPrune|TestRemote'` passing with buildah.
- [x] 3.3 Update `docs/user/reference/cache.md`,
      `docs/user/reference/cli/prune.md` and `docs/user/reference/remote.md` to say that after a coordinator prune,
      workers' caches hold nothing written before it from their next attempt,
      unless the record store is restored to a state from before the prune,
      that a record store is restored by replacing its whole directory while the coordinator is stopped,
      that a worker whose graph root moves leaves its old caches to delete by hand,
      that a prune leaves workers' container stores, how a full worker volume is recovered,
      including that reclaiming starts with the worker's first assignment or registration after the prune,
      and that restarting a worker that gets no work makes it reclaim,
      how to clear a damaged cache epoch on a stopped coordinator without losing results,
      how to discard an epoch's caches on a stopped worker before starting it against a record store restored to that
      epoch.
      Verify with markdownlint and that each page's example output matches the CLI.

## 4. The chart and the development environment

- [x] 4.1 In `remote/helm/vamos/templates/workers.yaml`,
      keep each pool's Deployment while `workers.persistence.enabled` is false,
      and otherwise render a StatefulSet with a headless Service per pool,
      `podManagementPolicy: Parallel` and a `containers` volume claim template;
      add `workers.persistence` (`enabled: false`, `size`, `storageClass`, `accessModes`,
      `retention`) and `workers.toolCaches.enabled: false` to `values.yaml`, documented there with the filesystem,
      sizing, full-volume, changing-the-claim and trust notes, when to force-delete a worker's pod,
      that the retention policy is on by default from Kubernetes 1.27 and behind a gate from 1.23,
      what persistence replaces of `containerStore`, how to delete a stuck pod after rolling back a persistent pool,
      how to replace a claim with `kubectl delete pvc --wait=false` before its pod, and how to switch a pool's kind,
      when turning persistence off keeps the claims, under `whenDeleted: Retain` and, to scale to zero first,
      `whenScaled: Retain`, and pass `--tool-caches` when enabled.
      Verify with `helm lint --strict remote/helm/vamos` and `helm template ... | kubeconform -strict -summary`,
      each rendered pod template compared against every selector, in both directions.
      These must render: the defaults; persistence on; tool caches on; one pool overriding both;
      a release and pool whose names make the StatefulSet's longer than 52 characters, or its pod labels longer than 63,
      or contain a dot, applied to a kind cluster;
      a persistent pool's Service and StatefulSet sharing their name;
      a new persistent pool with an uppercase name, made lowercase;
      a release whose pool `foo` and pull-through cache `worker-foo` already share a label, with persistence off;
      an upgrade from the previous chart with `--reuse-values`, where both new settings are absent;
      and an upgrade of a pool with a lowercase dotted name, whose Deployment keeps its selector.
      These must fail to render: two pools whose made names collide in one kind;
      a persistent pool `foo` beside a Deployment pool `foo-persistent`;
      and a persistent pool `foo` beside a pull-through cache named `worker-foo-persistent`.
- [x] 4.2 Update `NOTES.txt` and the chart's test if they name the Deployment,
      and run the chart's checks in `.agents/kb/smoke-checks.md#kubernetes` on kind, then,
      as a section of its own after K5, which expects two workers,
      scale the pool to one worker with persistence
      and tool caches on: build a probe task in a named workspace with the parameter `one`,
      then `two`, and see the second's step list the marker `one`;
      delete the worker's pod, build with `three`, and see `one` and `two` listed;
      turn persistence off and on with `helm upgrade`, once without scaling,
      once staged in two upgrades that remove a colliding pool before adding a persistent one,
      checking that while both controllers run neither selects the other's pods,
      and once scaling to zero first as the values file says,
      and check that each claim's UID and the cache marker survive the switch off and back on;
      with disposable claims, set `whenScaled` and then, separately,
      `whenDeleted` to `Delete` and check each against the claims it removes;
      persistence is checked on one node,
      and the values file says cross-node reattachment depends on the storage class's topology;
      with two replicas, check that each has its own claim and that a replaced pod has a new UID and its original claim;
      and, separately, change the claim's size as the values file says,
      checking which claims were retained and what spec each has afterwards.
      Record the steps in `.agents/kb/smoke-checks.md`.
- [x] 4.3 Start the compose workers with `--tool-caches` in `remote/compose.yaml`,
      and say so in `.agents/kb/remote-environment.md`.
      Verify with the probe of 4.2 through the compose coordinator, with one worker.

## 5. Integration

- [x] 5.1 Run `scripts/check full` and the remote smoke checks of `.agents/kb/smoke-checks.md`,
      and verify that every scenario of the change's spec delta has a passing test.
