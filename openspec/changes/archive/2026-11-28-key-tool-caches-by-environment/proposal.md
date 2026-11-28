# Proposal

## Why

A tool cache today is one directory per workspace, label and owner, shared by every target that mounts it, whatever
image the target's steps run in. A tool whose cache misses a change to its environment, as Go's build cache misses a
change to the C headers and libraries cgo uses, then reuses what was built against another one. The root `BUILD`
works around this in `go()` (`BUILD:19-64`): a shell script that digests the image's packages and `/usr/local` inside
every step and points `GOCACHE` at a subdirectory named by that digest. Every workspace with such a tool would have to
rewrite that, and the digest still misses a file changed in place. Vamos already knows each image's ID, which changes
whenever anything in the image does, so it can keep the cache apart for each environment itself.

## What Changes

- `mount()` takes `environment`, the label of a target whose image names the environment the cache belongs to: the
  mounting target's base, or a base of that base, transitively, a pull included. A build refuses any other target,
  `scratch`, and a tool cache; a name a loaded package doesn't declare fails as the loader fails on one, with a
  suggestion when it has one, a label in a package with no BUILD file is refused as naming no package, and one in a
  package the build hasn't loaded, whose BUILD file the loader finds without error, as outside the bases.
- Without `environment`, the cache's environment is the mounting target's base image.
- A standalone local executor keeps a workspace's cache apart for each environment's image ID, as it already does for
  each owner and group: a target whose environment image has not used the cache finds it empty, and a target that
  returns to an earlier environment image finds what that one left.
- Naming an environment adds nothing to any action key, as where the executor keeps a cache already does not; the base
  image is keyed as before. Adding or changing only a mount's `environment` on an otherwise identical target reuses its
  result; the root `BUILD`'s rewrite changes its Go targets' steps too, so they run once.
- A result's provenance records, for each workspace cache its attempt mounted, the environment's image ID.
- The root `BUILD` drops the shell digest in `go()`: its Go tasks mount `go-build` with `environment = "golang"` for
  `build` and `environment = "check-tools"` for `lint`, `vulnerabilities` and `test`, and set `GOCACHE` and
  `GOLANGCI_LINT_CACHE` with `build_env()`.
- **BREAKING** (cache warmth, not results): a cache that targets with different bases shared until now is kept apart for
  each base after the upgrade, and what earlier builds left in the old layout is not mounted again; it stays on disk
  until the next standalone `vamos prune`. A target whose base holds the project's source, such as a task on a layer
  that adds a glob, starts with an empty cache after every source edit unless its mount names an `environment` above
  that layer. Two targets share a cache only when their environments resolve to the same image ID, whatever labels or
  chains lead there. Today one directory serves every base; by default, targets on different bases now stop sharing,
  even if both are built on `tools`, unless their environments, named or defaulted, resolve to one image, and `tools`
  configured for two platforms is two images. A cache whose contents don't depend on the image, such as Go's module
  cache, can't be shared by targets whose environments never resolve to one image. Raising `graph.Version` to 6 means
  clients and coordinators of different versions refuse each other's graphs, so a coordinator is drained before the
  upgrade. No result, key or BUILD file breaks, but such BUILD files need `environment` to stay incremental.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `tool-caches`: `mount()` gains `environment`; a cache is kept apart for each environment image, defaulting to the
  base; loading refuses an environment that is not in the target's base chain; naming an environment adds nothing to the
  key; `vamos update` passes over environments that only a build's binding would refuse, while a malformed label fails
  as any bad `mount()` argument does; targets on scratch are kept apart by platform; provenance records the environment
  image of each workspace cache mounted; the warm-cache, workspace, owner and `--no-tool-caches` requirements name the
  environment, and their scenarios hold it fixed.

## Impact

- `internal/load`: `mount()` argument, resolution of `environment` against the target's configured base chain, error
  messages.
- `internal/graph`: each mount pairs its `graph.ToolCache`, which the action key covers, with an optional environment
  node, which it does not; `graph.Version` goes to 6, so clients and executors of different versions refuse each
  other's graphs.
- `internal/sched`: `Request` carries each cache's environment image ID, resolved from the scheduler's built images,
  outside `Action`.
- `internal/run`: the persistent cache directory's leaf name gains the environment image, so prune counts one cache
  for each environment; provenance records it.
- `internal/cache` (`records.go`) / provenance JSON: a new field on each recorded workspace cache.
- Docs: `docs/user/reference/build/tool-cache.md`, `docs/design/storage.md` (tool caches, outside the key),
  `docs/user/reference/remote.md` (draining before a graph version upgrade), `internal/run/doc.go`,
  `internal/sched/doc.go`, `.agents/kb/self-build.md`, the root `BUILD` comments.
- Tests: `internal/cli/toolcache_test.go` derives the client's graph version rather than the literal 5.
- Existing workspaces: caches start cold once per environment after the upgrade.
