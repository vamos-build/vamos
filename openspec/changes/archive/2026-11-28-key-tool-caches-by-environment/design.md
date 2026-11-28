# Design

## Context

See proposal.md for why. The relevant current state:

- `mount(label, path)` (`internal/load/toolcache.go`) resolves, as the target's template is made, to a
  `graph.ToolCache` with path, label, owner and group. `Layer.ToolCaches` and `Task.ToolCaches` hold them, and
  `sched.Action.ToolCaches` embeds them as they are, so every field of `graph.ToolCache` is part of the action key.
- A target's base is configured later, per parameters and platform (`configurer.image` in `internal/load/config.go`),
  so one label can stand for several configured nodes, such as `dep("tools", platform = EXEC_PLATFORM)`.
- The scheduler knows the image ID of every built node (`s.images[ref].id`). It fills `Action.Base` from the base's
  entry, and fills metadata outside the key, such as `Request.Workspace` and `Request.NoToolCaches`, on `Request`.
- A standalone local runner keeps a cache at
  `tool-caches/<digest(workspace)>/<digest(label)>/<owner>-<group>-<mapping>/data`, publishing the label and owner
  levels with `publishDir` (`internal/run/toolcache.go`). Prune counts the owner level's directories. Workers and
  `coordinator --local` always use an empty directory of the attempt's own.
- Provenance records each mounted cache as `cache.ToolCacheUse{Label, Empty}`.

## Goals / Non-Goals

**Goals:**

- The executor chooses a cache's directory by an environment image ID that the scheduler resolves, so that no BUILD
  file has to digest its own environment.
- The action key, `ActionVersion` and attempt sharing stay as they are; `graph.Version` goes to 6.

**Non-Goals:**

- Keeping caches on workers or a coordinator. They still give every cache empty.
- Reading or migrating caches that earlier versions left. They are not mounted again and go with the next standalone
  `vamos prune`.
- Pruning old environments' caches one at a time.
- An environment outside the target's base chain, such as an arbitrary layer, a task, or a digest given as a string.
- Keeping apart scratch targets of one platform that add different toolchains. They share one cache for each platform,
  and the tool cache reference sends such setup to a real base layer or a cache label of its own.

## Decisions

### `environment` names a target in the base chain, not any target

Any ancestor's image ID is already known when the target is scheduled, because the base chain is built first.
Allowing an unrelated target would mean adding a dependency edge that builds an image only to name a directory, and the
cache would not be tied to the environment the steps actually run in. A task cannot be in a base chain, so it is
refused by the same rule.

*Alternatives:* the full action key, which changes on every source edit, so the cache would be cold almost every time;
the base image only, which goes cold for the root `BUILD`'s checks, because their base `check-source` holds the source;
a free-form string key, which leaves keeping it in step with the environment to the author, as `go()` does today.

### The label is resolved with the template; the node is bound with the configured base chain

`resolveMounts` checks the `environment` label's syntax and canonicalizes it, resolving it relative to its package as
the cache's own label is, except the bare reserved word `scratch`, which it keeps as itself, and keeps it in the
template. A label whose target name is `scratch`, such as `:scratch` or `//pkg:scratch`, is malformed, as `checkName`
refuses that name for any target. In a top-level `.star` call, where `newMount` already refuses a cache label that
doesn't start with `//` as the call runs, the environment's syntax check applies the same rule as the call runs, naming
the `environment` argument, so bare `scratch` there is a malformed label, not the reserved word, and makes loading the
module fail wherever the mount is used, which a build reports and `vamos update` handles as any module load failure in
that discovery phase, as the spec says. The check needs the call's context: a mount made in a top-level `.star` call
takes only absolute labels, while one in a BUILD file, the root's included, takes relative ones, so `mountValue` keeps
which it was rather than an empty package for both. Bare `scratch` thus differs by where the mount is written: in a
BUILD file it passes `vamos update` and is refused at binding, while in a `.star` module it is malformed as the module
loads; the tool cache reference says so. The syntax check is its own, rejecting a package component the loader couldn't
use, such as one holding a NUL byte, since today's parser accepts strings such as `""`, `":"` and `"tools:base"` and
leaves declaration lookup to reject them; `None` is taken as not giving it. So a malformed label is a bad `mount()`
argument wherever `vamos update` sees it, fatal in its strict literal checks and making discovery uncertain in its later
sweep, though update never binds. Refusing a tool cache or an undeclared name waits for binding, like the ancestry
check, because `vamos update` checks templates and literal mount lists before its pinning configurer exists, and a
refusal there would abort the update or make pin discovery uncertain. Which node it means depends on how the base chain
is configured, and `configurer` configures a shared base only once and also follows `add()` dependencies, so binding
does not ride on its traversal. Once configuration is done, one depth-first walk over the base forest alone, from each
root to the targets built on it, keeps a stack of nodes for each label. At each node, its mounts bind first, each
environment to the top of its label's stack, if it has one, so the stacks hold only strict ancestors: the nearest
configuration in that node's own chain, never the node itself and never one on a sibling branch. A label with no stack
entry is classified, without loading any package, through the loader's guarded lookup, `checkPackageDir` and then
`findBuildFile`, which finds `BUILD` or `BUILD.vms` and never a directory of that name, shared with the loader and
telling a missing BUILD file from other failures by a sentinel error rather than message text. The bare reserved word
`scratch`, which `resolveMounts` keeps as itself rather than resolving it against the package, is refused with a message
that `scratch` is never an environment, which names a pull or layer in the chain; a tool cache is refused as a tool
cache is elsewhere; a name undeclared in a loaded package is refused as the loader refuses one, with its suggestion of
the closest target when it has one and its usual fallback when it doesn't, as for a package declaring only the mounted
cache, so a typo such as `tols` suggests `tools`; a label in a package never loaded that has no BUILD file is refused as
naming no package, so a typo such as `//tols:check-tools`, with no `tols` directory, says so; any other failure of the
lookup, such as a path through a file, both files present or a symbolic link, is reported with the loader's own error,
as for any package; and anything else, a declared target or an unloaded package whose BUILD file the lookup finds, is
refused as outside the bases. Which packages count as loaded depends on everything the build loads, the targets named
and their `add()` dependencies included, so the same BUILD files can give a suggestion on one command line and an
outside-the-bases refusal on another; the tool cache reference says so. Once its mounts are bound, the node is pushed
onto its label's stack for its descendants, and popped on leaving, restoring any configuration it shadowed. Roots and
children are visited in label order, then by configuration, so with several bad mounts the same refusal is reported
every time. Every refusal at binding names the file, line and column of the mounting target's declaration and its
configuration, as template errors do today, so two configurations of one label can be told apart. Environments stay out
of `Node.Refs()`: they add no edge, and the ancestry check runs only after the base references it walks are validated.
After sorting, each node and mount costs one step, so binding stays linear however the chains are shaped; the existing
cycle check keeps its own cost. `vamos update`'s pin discovery, which configures with `cr.pinning` so that targets that
can't build still report their pulls, skips binding altogether: an environment chooses no pull, so a bad one, whether
missing, a tool cache or outside the chain, in a literal or a computed mount, fails the build that loads it, never the
update. The loader's cycle check sees only targets still being configured, so a chain can hold one label twice when the
inner configuration was configured first; then the nearest configuration binds, as the spec says, and an `internal/load`
test pins it on a synthetic configured graph, so that a change of root order can't turn the fixture into a cycle error.
The bound node goes into mount data owned by the configured target, never into its template's slice, which
configurations of one template share, and is lowered to a `Ref` once the base chain has been lowered. The lookup is by
label alone and configures nothing: it picks the configuration the chain already has, so a base selected with
`dep("tools", flavor = "release")` is found as `environment = "tools"` without asking for its required parameter again.

### A graph mount pairs the cache with its environment

`graph.ToolCache` is embedded in `Action`, so a field there would enter the key. Layers and tasks instead hold
`[]graph.Mount`, each embedding `ToolCache` anonymously, so that its JSON stays a flat entry, with an extra
`environment` field (`json:"environment,omitempty"`) holding an `*Ref`, where nil means the base. `graph.Version` goes
to 6, because both the encoding and the validation change, as `.agents/kb/architecture.md` requires. The scheduler
copies the `ToolCache` of each mount into `Action.ToolCaches`, so the key's encoding is unchanged. Pairing them avoids
parallel-slice alignment, and the pointer avoids treating `Ref` 0, a real node, as "unset". The graph's validation,
which an executor runs on a graph it receives, checks that every environment is a strict ancestor of the node in range:
its base or a base of that, never the node itself, `Scratch` or a `Ref` outside the graph. One depth-first pass over the
base forest gives each node entry and exit times, so each check is a constant-time interval test, and a hand-built deep
chain in which every layer names the root cannot make validation quadratic.

*Alternatives:* a parallel `CacheEnvironments []Ref`, which needs a sentinel and length rules; a `json:"-"` field on
`graph.ToolCache`, which a graph sent to a coordinator, itself JSON, would lose.

### The scheduler resolves image IDs onto `Request`, in process only

The scheduler fills `Request.CacheEnvironments`, a map from each mounted cache's label, unique within a target, to its
environment's image ID, from `s.images`; for the default it uses `Action.Base`, and on scratch `scratch` joined with a
normalized `os/arch[/variant]` platform, as `scratch/linux/arm64`: a layer's `Action.Platform`, its image platform,
emulated or not, and a task's `Request.RunPlatform`, since `Action.Platform` is left out for tasks; so scratch targets
for two platforms keep apart, since no environment can be named for them, while action keys stay as they are. It is
tagged `json:"-"`, like `Request.Secrets`: only a standalone local runner, in the job's process, chooses a directory by
it. Workers and `coordinator --local` give every cache empty, so they need no environment, the worker wire grows by
nothing, and executors of different versions see the same assignments. A map by label, rather than a slice beside
`Action.ToolCaches`, cannot fall out of step with it. Only the persistent branch of `openToolCaches` reads it, and a
label missing there fails the attempt before its steps; a worker's request, decoded from JSON, has a nil map and gives
every cache empty without reading it. `prepareTarget`, which builds the request, fills it from the node's mounts, the
list that `inputs` projects into `Action.ToolCaches`, so both come from one source. Like `Request.Workspace`, it does
not affect which attempt a job joins: two jobs that compute the same key but name different environments share one
attempt, and that attempt uses whichever environment started it. A job that joins or reuses sees that attempt's
provenance. This is the trade-off workspace names already make.

### The environment is part of the leaf directory's name

The path becomes `.../<digest(label)>/<owner>-<group>-<mapping>-<env>/data`. `<env>` is the image ID's hex, or
`digestName` of a non-digest value such as `scratch/linux/arm64`. The leaf is published by `publishDir` with `data`
already inside, as the owner level is now. An extra level published empty would be at risk, because Linux `rename`
replaces an empty directory, so a racing attempt could swap it out. Prune keeps counting the visible leaf directories it
takes out of use, whatever layout made them, so the count becomes one for each workspace, label, owner, group, ID
mapping and environment, plus any directory an earlier version left. The `api.Pruned.ToolCaches` comment is corrected to
say so.

### Provenance gains `environment`

`cache.ToolCacheUse` gains `Environment string` (`omitempty`), the request's environment for that cache: the image ID as
a canonical `sha256:` digest, as result records encode image digests elsewhere, though the scheduler holds bare hex, or,
for a target on scratch, the same `scratch/<platform>` value the directory was chosen by; never the hex the directory
name derives from it. It is recorded only for a workspace's cache: a cache given empty was chosen by no environment, so
it has none, and the worker never needs the ID.

### The root `BUILD` uses it

`go()` becomes a thin wrapper, or goes away: tasks set
`build_env(GOCACHE = "/cache/go-build/go", GOLANGCI_LINT_CACHE = "/cache/go-build/golangci-lint")` and mount
`go-build` with `environment = "golang"` for `build` and `environment = "check-tools"` for `lint`, `vulnerabilities`
and `test`. The `.agents/kb/self-build.md` caveat about package files changed in place goes away, because the image ID
covers every file.

## Risks / Trade-offs

- [Naming an ancestor asserts that the layers and steps after it change nothing the tool's cache misses. If a descendant
  layer installs a different C header, Go's cache scoped to `tools` can reuse objects built against the old one, and a
  job with the same key may reuse that result. The default, the base, still leaves the target's own steps: a step that
  changes a header before running Go has the same problem, as it does today] → The tool cache reference says so where it
  documents `environment`. It recommends naming the layer that installs the toolchain and everything it reads. The
  recovery, in order: correct the environment; if any configuration will still mount a directory a wrongly scoped target
  wrote into, close other handles on the store and run a standalone `vamos prune`, confirming that it succeeds before
  builds resume, and stop there, since a prune removes the results too; otherwise, wait for every warm attempt for the
  affected keys, from any target or workspace that builds the same action, to finish, or cancel it and wait for it to
  exit, since an attempt that already has a result can still publish it, and start no new warm attempt until the clean
  results are recorded; then run `--no-tool-caches --rebuild` on each affected configuration, in dependency order,
  naming it as it is configured, with its parameters, since `--rebuild` forces only the targets named and a dependency's
  label alone builds its default configuration. That replaces those results and leaves the persistent cache as it was;
  correcting the environment is what fixes later builds. A stale result under a key the rebuild never computes, or one
  whose writers can't all be found, stays until a standalone `vamos prune`, the safer recovery then. A cold rebuild
  leaves a contaminated directory, such as an ancestor's, as it was, so the next miss would reuse it, which is why that
  case prunes first.
- [A rebuilt environment layer with a new image ID, for example after `--rebuild` or a prune of results, starts a cold
  cache even when its contents barely changed] → This is the intended trade: no wrong reuse. It matches how `go()`
  behaves today when the package set changes.
- [Old environments' caches pile up until a prune, and under the default a target whose base holds the source leaves a
  whole new cache directory, possibly gigabytes, on every edit, where `go()` made one only when the package set changed]
  → The tool cache reference says so beside the default and recommends naming an environment above the source layer, as
  the root `BUILD` does; a standalone `vamos prune` reclaims them. Pruning old environments one at a time stays a
  non-goal.
- [An attempt shared by jobs naming different environments uses one of them] → No effect on the key. Documented beside
  `Request.Workspace`.

## Migration Plan

None. After upgrading, the first build in each environment starts with an empty cache. What earlier versions left waits
for `vamos prune`. As with any `graph.Version` change, a coordinator is upgraded with no job unfinished: a version-5
job's journal still decodes, but resuming it fails graph validation with "version 5, want 6". A BUILD file whose cached
targets sit on a layer holding the source adds `environment` to stay incremental, as the root `BUILD` does. A result
built from a stale shared cache before the upgrade still hits afterwards, since neither the upgrade nor an `environment`
changes its key: follow the recovery in the first risk above, or run a standalone `vamos prune`.
