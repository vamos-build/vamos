# Tasks

## 1. Load and graph: `mount(environment = ...)`

- [x] 1.1 Replace `ToolCaches []ToolCache` on `graph.Layer` and `graph.Task` with `[]graph.Mount`, each embedding a
  `ToolCache` and adding an `Environment *Ref` (`omitempty`), keep `Node.ToolCaches()` returning the `ToolCache`s, raise
  `graph.Version` to 6 with its comment, deriving the client version in `internal/cli/toolcache_test.go`'s
  `TestClientRefusesGraphVersion4` from `graph.Version` rather than the literal 5, and extend graph validation, with
  entry and exit times from one pass over the base forest, to refuse an environment that is not a strict ancestor in
  range. Verify with `internal/graph` tests: a hand-built graph naming an unrelated node, the node itself, `Scratch` and
  an out-of-range `Ref`, `Ref` 0 as a real environment, several mounts surviving a JSON round trip in path order, newly
  encoded JSON holding flat `path`, `label`, `owner`, `group` and no `environment` for a mount on the base, a version-5
  graph refused, and a deep chain in which every layer names the root as its environment staying within the existing
  validation scalability test's bounds.
- [x] 1.2 Give `mount()` an `environment` argument (`None` means unset) in `internal/load/toolcache.go`, show it in
  `mountValue.String()`, canonicalize it in `resolveMounts`, keeping bare `scratch` as itself, and keep it in the
  template, refusing a tool cache or an undeclared name only at binding, and bind it, after configuration, in one walk
  of the base forest that binds each node's mounts before pushing the node onto its label's stack, to the nearest
  configuration of that label in the target's chain, refusing a label not in the chain with the messages the spec gives.
  Verify with `internal/load` tests for each refusal, each naming the declaration's position and configuration, for
  `""`, `":"` and `"tools:base"` refused as malformed where `vamos update` sees them, for `:scratch` and `//pkg:scratch`
  refused as malformed, for a package component holding a NUL byte refused as malformed on both discovery paths, for a
  `.star` helper calling `mount()` from BUILD evaluation and from a function of `ctx` resolving relative labels in the
  caller's package, with a malformed literal's error pointing at the `mount()` call, for bare `scratch` in a top-level
  `.star` call refused by the environment's own syntax check, naming the `environment` argument rather than the cache
  label, for a package holding both BUILD files refused with the loader's error rather than as outside the bases, for
  absolute labels accepted and relative ones refused in a top-level `.star` call while relative ones are accepted in the
  root BUILD file, for `environment = "scratch"` refused at binding, saying that `scratch` is never an environment, not
  as a misspelled target, for an error from a static mount bound in a non-default configuration naming that
  configuration, for a target naming a non-immediate ancestor binding to that ancestor and its `Node.Refs()` being
  exactly its base and other references, with no environment edge, for a base configured on two platforms binding to the
  right node, and for a base selected with a required parameter found by label without asking for it again, for a chain
  holding a label twice, configured inner first, binding the nearest, on a synthetic configured graph, for `environment
  = None` behaving as omitted, for a chain of mounts naming its root binding in linear time, for a shared base reached
  from two targets binding for both, for a label configured only on a sibling branch being refused, for a layer naming
  its own label with no other configuration in its chain refused with the spec's message, for a layer naming its own
  label above an inner configuration binding the inner one, for a shadowed configuration restored before a sibling is
  visited, for two bad mounts reporting the same refusal every run, for `vamos update`'s pin discovery reporting the
  same pulls, with no uncertainty, when a literal or a computed mount names a missing label, a tool cache or a target
  outside its chain, failing the update on a malformed label in a literal mount list of a target found by the initial
  scan or reached by a static edge and leaving pin discovery uncertain for one a function of `ctx` returns or in a
  target found only by a computed edge, including a sibling target of a package a static edge reaches through another
  target, and a target checked later with no incoming edge, a package with only `BUILD.vms` found as a package, a
  directory named `BUILD` not counting as one, a label through a file such as `//README.md:tools` and a symbolic-link
  package reported as the loader reports them, passing over bare `scratch`, a typo in a loaded package suggesting that
  package's targets, a loaded package declaring only the mounted cache failing with the loader's fallback and never
  suggesting the tool cache, a label in a package nothing loads refused as outside the bases when the package exists and
  as naming no package when its BUILD file doesn't, a relative label in a package whose directory name holds a colon
  binding and misspelled, classification loading no package during a build, for an environment label in a top-level
  `.star` call resolved as its cache's label is, and for one graph holding a static target on both platforms, so both
  configurations share its template, whose mounts bind to different nodes without sharing the template's mount data.
- [x] 1.3 Add the scenarios of "Loading refuses an environment outside the target's bases" to
  `internal/features/tool_caches_test.go`. Add `vamos update` feature tests over the same literal and computed mounts,
  checking that the lockfile keeps a used pin and drops an obsolete one, that an environment naming a package nothing
  else loads doesn't bring that package's pulls into the lockfile, that one malformed literal mount in a hidden package
  fails the update when its target is reached by a static edge but keeps an obsolete pin when it is reached by a
  computed one, and that it keeps the pin too when a static edge reaches only a sibling target of the same package,
  checking that the malformed sibling, and no other discovery error, is what made discovery uncertain. Add the "A
  misspelled package as the environment" scenario. Add the scenarios of "A .star mount checks its environment as the
  module loads", including the hidden module reached only through a computed edge, checking the lockfile, paired with a
  syntactically valid module in the same place that lets the same update drop the stale pin. Pair an update test of a
  mount from an imported top-level `.star` module with one from a BUILD file, checking the outcome and the lockfile of
  each, and reach the package holding both BUILD files only through the environment label. Make each fixture valid apart
  from the environment under test: every mounting target has a `run()` step, an added task has an output, and pulls are
  qualified when declared in another package. Verify they pass without buildah.
- [x] 1.4 Document `environment` in `docs/user/reference/build/tool-cache.md` (Mounting a cache): the default, the
  base-chain rule, what naming an ancestor asserts about the layers after it, that under the default a target on a
  source layer leaves a new cache directory on every edit until a prune, `--no-tool-caches --rebuild` as the way out,
  rebuilding each affected configuration in dependency order, replacing the page's guidance on hand-written environment
  digests, when to prefer a standalone prune, such as when an affected configuration can't be named with `--set`, a list
  element holding a comma being one, that the same mount can get a suggestion on one command line and an
  outside-the-bases refusal on another, since which packages are loaded depends on what the build loads, following the
  design's single recovery, which finishes or cancels every warm attempt for the affected keys before it and holds new
  ones until its result is recorded, with a standalone prune as the fallback, and that an image-independent cache, such
  as Go's module cache, is no longer shared across unrelated base chains, and that targets directly on `scratch` share
  one cache for each platform and cannot be split further, so such tool setup belongs in a real base layer or behind a
  cache label of its own, while targets built on a scratch layer name that layer. Rewrite the page's examples whose
  cached target sits on a layer that adds the project's source, such as its lint example, to name an `environment`.
  Update `internal/load/doc.go` and `internal/graph/doc.go` where they describe mounts. Verify with the documentation
  checks in `.agents/kb/documentation.md` and `markdownlint-cli2`.

## 2. Scheduler and executor: keep caches apart by environment image

- [ ] 2.1 Add `Request.CacheEnvironments`, a map from cache label to image ID tagged `json:"-"` and documented as
  outside the key like `Workspace`, and have `prepareTarget` fill it from the node's mounts, the list `inputs` projects
  into `Action.ToolCaches`, using `s.images` for named environments and `Action.Base` for the default, and on scratch
  `scratch/` with a layer's image platform or a task's run platform, normalized; the local runner, only when choosing a
  persistent directory, fails an attempt whose map lacks a mounted label. Verify with `internal/sched` tests the exact
  scratch token and an unchanged action key for a task under two executor platforms, the image-platform token for an
  emulated scratch layer, and that the key of an action with mounts matches a digest pinned before this change, with and
  without an environment, that two labels configured to one image give one ID, that a joined job sees the starting
  attempt's environment in provenance, and that a hit on a result recorded without an environment returns its provenance
  without one; and with `internal/run` and `internal/coord` tests that a populated map is absent from an assignment's
  JSON and that the decoded request, with its nil map, runs a mount given empty with no environment in provenance, while
  a persistent attempt whose map lacks one of its labels fails before any step runs.
- [ ] 2.2 Name the leaf directory `<owner>-<group>-<mapping>-<env>` in `persistentToolCache`, still published with
  `data` inside, and update the comments on `toolCachesDir`, `persistentToolCache`, `countToolCaches` and
  `api.Pruned.ToolCaches`. Update the exact directory assertions in the layout and remapped-builder tests. Verify with
  `internal/run` tests, including scratch layers and scratch tasks for two platforms each choosing two directories, and
  `linux/arm64` and `linux/arm64/v8` choosing one, and that `toolcache_prune_test.go` counts one cache for each
  environment.
- [ ] 2.3 Add `Environment` (`omitempty`) to `cache.ToolCacheUse` and record it for a workspace's cache only. Record the
  image as a `sha256:` digest. Verify on the mounting target's own result, not merged by label across results, that a
  record without the field still decodes, that a clean run's JSON omits it, that two mounts declared in reverse path
  order with distinct environments each record their own ID on the result, that an empty cache records none, and that a
  fresh persistent cache on scratch records `scratch/` and its platform and is not given empty, with `linux/arm64/v8`
  recorded in its normalized form; correct the `Action.Base` comment in `internal/sched/action.go`, which spells the
  sentinel `Scratch`; and add the provenance scenarios.
- [ ] 2.4 Add the scenario of "Targets on scratch are kept apart by platform", which skips without emulation, written
  relative to the host with `anotherPlatform()` and `GivenThisMachineEmulates`, and the buildah scenarios of "A cache is
  kept apart for each environment" and "Naming a mount's environment keeps the hit" to
  `internal/features/tool_caches_test.go`. Keep a non-root writer in the owner rule by running its step as user 1000
  with `su` on the same image. Change the existing owner and `--no-tool-caches` scenarios as the spec's MODIFIED blocks
  do, so that the environment stays fixed (no change of base in `tool_caches_test.go`'s owner rule). Verify the full
  suite passes under chroot isolation.
- [ ] 2.5 Update `docs/design/storage.md` (the tool caches layout, prune count and the outside-the-key diagram),
  `docs/user/reference/build/tool-cache.md` (Workspaces and owners: kept apart by environment; old caches wait for a
  prune), and `internal/run/doc.go` and `internal/sched/doc.go` where they describe cache directories or request
  metadata. In `docs/user/reference/remote.md`, beside the restart guidance, tell operators to drain builds before
  upgrading to a vamos whose graph version changed, since an interrupted job's graph fails validation when resumed, and
  to resubmit any such job. Verify with the documentation checks and `markdownlint-cli2`.

## 3. Root `BUILD`: drop the shell digest

- [ ] 3.1 Replace `go()` in `BUILD` with `build_env(GOCACHE = ..., GOLANGCI_LINT_CACHE = ...)` and plain `run()`,
  mounting `go-build` with `environment = "golang"` in `build` and `environment = "check-tools"` in `lint`,
  `vulnerabilities` and `test`, and rewrite the comments above it, on the `go-build` `tool_cache` and on
  `markdown-tools`, that describe the shell digest. Verify, from a fresh store or counting only directories created
  during the check, that `vamos build lint` succeeds and fills one cache directory under `tool-caches/`; that after
  changing one Go source file, `lint` runs again in that same directory, whose `go` and `golangci-lint` subdirectories
  still hold the first run's entries; and that `vamos build release` succeeds, as `.agents/kb/self-build.md` describes.
- [ ] 3.2 Update `.agents/kb/self-build.md`: the cache is now kept apart by the `check-tools` image ID, and the caveat
  about package files changed in place is gone. Verify with the documentation checks and `markdownlint-cli2`.

## Workflow follow-up

- Archive the change once every task is done and verified, so that the `tool-caches` main spec takes the delta.
