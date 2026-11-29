---
title: "tool_cache()"
description: "Keeping a tool's own cache, such as Go's build cache, between builds."
---

A tool cache is a directory that the executor keeps between builds
and lends to the `run()` steps of the tasks and layers that mount it,
so that a compiler or package manager finds what it cached the last time,
and an edit rebuilds incrementally.

```python
tool_cache(name = "go-build", path = "/cache/go-build")

layer(name = "source", base = "tools", steps = [add("code", "/src")])

task(
    name = "lint",
    base = "source",
    tool_caches = [mount("go-build", environment = "tools")],
    steps = [
        workdir("/src"),
        build_env(GOCACHE = "/cache/go-build"),
        run(["go", "vet", "./..."]),
    ],
)
```

| Argument | Description | Default |
| --- | --- | --- |
| `name` | Name of the cache | Required |
| `path` | Absolute container path where the cache is mounted, unless a mount overrides it | Required |
| `owner` | Numeric user ID that owns the cache's directory | `"0"` |
| `group` | Numeric group ID of the cache's directory | `"0"` |

A `tool_cache()` takes no other argument, and its mistakes fail as the `BUILD` file loads,
whether or not a target mounts the cache.
It sets no environment variable:
many tools find their cache at its default path,
and a step that needs a variable to find it sets one with `build_env()`.

## Mounting a cache

[`task()`](task.md) and [`layer()`](layer.md) take `tool_caches`, a list of `mount()` values.
`mount(label)` names a `tool_cache()` by label, from any package of the workspace,
and `mount(label, path = "/other")` mounts it at another path;
`path = None` is the same as leaving it out.
One cache can be mounted at different paths by different targets,
and the cache is shared by every target that mounts it in the same environment.

```python
tool_cache(name = "go-mod", path = "/go/pkg/mod")

layer(
    name = "deps",
    base = "golang",
    tool_caches = [mount("go-mod", path = "/root/go/pkg/mod")],
    steps = [
        add("modules", "/src"),
        workdir("/src"),
        build_env(GOMODCACHE = "/root/go/pkg/mod"),
        run(["go", "mod", "download"]),
    ],
)
```

### The environment

A cache is kept apart for each environment, the image that its contents were made against,
so that a tool whose cache misses a change to the image, as Go's build cache misses a change to the C headers and
libraries that cgo uses, never finds what it made in another.
By default the environment is the image of the mounting target's base.
`mount(label, environment = "tools")` names another: the label of a pull or layer among the target's bases,
its base or a base of that, at any depth,
resolved relative to the `BUILD` file's package as the cache's own label is.
`environment = None` is the same as leaving it out.
The environment is the configuration of that label that the target's own chain of bases holds,
so `environment = "tools"` names `dep("tools", flavor = "release")` in a chain built on it,
and the `tools` for each platform in a target configured for several.
Two targets share a cache only when their environments are one image, whatever labels lead there;
a rebuilt environment with a new image ID, after a change to it or `--rebuild`, starts the cache empty.

Name the layer that installs the tool and everything it reads, above any layer that adds the project's source.
Under the default, a target whose base adds the source starts an empty cache after every edit,
and leaves a whole new cache directory behind each time, until [`vamos prune`](../cache.md#storage-and-pruning)
deletes them.
The lint example above names `tools` for this reason.
A cache whose contents don't depend on the image, such as Go's module cache,
is likewise shared only by targets whose environments are one image,
so targets on chains of bases that don't meet share it only if their environments, by chance, are the same image.

Naming an environment is your assertion that the layers and steps after it change nothing that the tool's cache
misses, as the default asserts it of the target's own steps.
A layer below the target that installs another C header, with Go's build cache kept for `tools` above it,
can make Go reuse objects built against the old header,
and the result is cached as any other, since the environment, unlike the base, is no part of the target's key:
naming one, or changing it, reuses the target's result.
To recover, first correct the environment.
Then, if any configuration will still mount a cache directory that a wrongly kept target wrote into,
such as the environment it named, close every other handle on the store and run a standalone `vamos prune`,
or, for builds on a coordinator, `vamos prune --coordinator <url>`,
after which every worker's attempts start with empty caches,
confirming that it succeeds before building again, and stop there, since a prune removes the results too.
Otherwise, wait for every attempt that builds the affected keys with a warm cache to finish,
from any target or workspace that builds the same action, or cancel it and wait for it to exit,
since an attempt that already has a result can still record it, and start no new such attempt until you are done.
Then rebuild each affected configuration with `--no-tool-caches --rebuild`, in dependency order,
naming it as it is configured, with `--platform` and `--set`,
since `--rebuild` forces only the targets named, and a dependency's label alone builds its default configuration.
That replaces those results and leaves the cache as it was.
Prefer the prune when an affected configuration can't be named so,
such as one whose list parameter holds an element with a comma, which `--set` would split,
or when the attempts that wrote the stale results can't all be found.

A target directly on `scratch` has no base to name, so its environment is the platform its steps run for:
a layer's image platform, emulated or not, and a task's run platform, that of the executor that runs it.
Targets on `scratch` for one platform share one cache, whatever their steps add, and nothing can split it further.
Install such a tool in a real base layer, or give it a cache label of its own,
and name that layer as the environment of the targets built on it.

Loading refuses an environment that isn't a pull or layer among the target's bases, naming the target,
the mount and the environment:
`scratch`, which is never an environment, the target itself, a task, a tool cache,
a target on another branch of the build, or one that isn't built at all.
A name that a package the build has loaded doesn't declare is refused as a misspelling, with a suggestion,
and a label of a directory with no `BUILD` file as naming no package.
Which packages a build loads depends on everything it loads,
so the same mistake can get a suggestion on one command line, and be refused as outside the bases on another.
A label that isn't one, such as `":"` or `"tools:base"`, is refused where `mount()` is called.
`vamos update` binds no environment, so it passes over one that names no base,
but treats a label that isn't one as any mistake in `mount()`'s arguments.
It fails on one in a literal `tool_caches` list of a target in a package it finds, or of one that such a target
names as it is given, without a function of `ctx`.
Anywhere else, such as a list that a function of `ctx` gives, a target that only a function of `ctx` leads to,
or a target beside one that is named so, it keeps the pins it can't confirm.
A malformed `mount()` in a `.star` file fails as loading the file does, wherever the update loads it.
In a `.star` file, a `mount()` called as the file loads takes absolute labels alone, as `dep()` there does,
so bare `"scratch"` there is no label and fails loading the file, while in a `BUILD` file it fails as it binds.

A target mounts each cache for every one of its `run()` steps, and for no `add()` step,
so a target that mounts caches needs a `run()` step.
What a step writes beneath a cache's path stays in the cache, never in a layer's image,
which holds an empty directory there.
A tool cache is no target: a command that builds or sends it, and a `base`, `dep()`, `add()` or publication check
that names it, fails.
A misspelled name suggests tool caches to `mount()` alone, and targets alone elsewhere.

## Caches never change what is built

Declaring a cache is your assertion that what it holds affects only how long a build takes, never what it makes,
just as a `run()` that fetches a pinned URL asserts that the URL always gives the same file.
Vamos takes the assertion as given and doesn't verify it.
What a cache holds, and whether it holds anything, is therefore never part of a target's cache key:
a warm cache never turns a hit into a miss, and a cold one never discards a result.
Where each cache is mounted, which cache it is, and its owner and group are part of the key,
so adding, moving or removing a mount reruns the target.

**An executor may give any cache empty**, and a build must succeed either way.
`vamos build` keeps each workspace's caches between builds on the machine it runs on.
A coordinator's worker keeps them only if it is started with `--tool-caches`,
as [on a coordinator](#on-a-coordinators-workers) describes;
other workers, and `vamos coordinator --local`, give every cache empty.
`--no-tool-caches` gives each attempt that a build starts empty caches of its own,
which its steps share and which are discarded when it finishes;
a result made with a warm cache is still reused, as is an attempt of another build already running with one,
and `--no-tool-caches --rebuild` reruns the named targets cold.
A standalone [`vamos prune`](../cache.md#storage-and-pruning) deletes every workspace's caches,
though a prune of `vamos coordinator --local` leaves them.
A prune of a coordinator deletes none itself: each worker that keeps caches starts them empty from its next
assignment or registration, and only then sets the earlier ones aside and deletes them.

Some tools can break the assertion:

- A tool whose cache misses a change it doesn't track can return what it made before the change,
  as Go's build cache misses a change to the C libraries and headers that cgo uses.
  The cache is kept apart for each [environment](#the-environment), whose image covers every file in it,
  so a step of the target itself, or of a layer between it and the environment it names,
  must not change what such a tool reads.
- A tool that trusts files' sizes and modification times can return a stale result,
  since Vamos gives every file it adds the same time,
  as `go test` does with its cached results; run `go test -count=1`, which keeps the build cache.
- A step that changes its cache's owner or mode must leave it usable by the cache's owner,
  or later builds fail with a warm cache and pass with an empty one.
  `vamos prune` repairs the cache, `--no-tool-caches` gets the attempts a build starts past it,
  though a target can still join another build's attempt that has the cache,
  and `--no-tool-caches --rebuild` reruns a named target cold.

## On a coordinator's workers

A worker started with [`vamos worker --tool-caches`](../cli/worker.md#tool-caches)
keeps each workspace's caches beside its container store,
kept apart by workspace, label, owner, group, ID mappings and environment as `vamos build` keeps them,
and gives each attempt the cache that earlier attempts on the same worker left.
Caches are the worker's own: an attempt on another worker of the pool finds its own worker's cache, or an empty one,
and the coordinator doesn't steer attempts towards the worker that holds a warm one,
so most attempts in a large pool start cold until each worker has warmed its own.
After a [prune on the coordinator](../cache.md#storage-and-pruning), every worker's next attempts start with empty
caches, whether or not the worker was running during the prune.
A worker without `--tool-caches`, or one paired with a coordinator from before workers kept caches,
gives every cache empty, and a pool whose workers differ builds every request the same way, only faster on some.
An attempt whose request names no workspace, as an API client's may, or a name that breaks a workspace name's rules,
is given every cache empty rather than failed, since the coordinator checks no names.
A build that passes `--no-tool-caches` gets empty caches on every worker, but a target of it that joins another
build's attempt already running on a worker with a warm cache gets that attempt's result, as `vamos build` does.

Turning `--tool-caches` on trusts every client of the coordinator alike.
Each client names its own workspace and nothing authenticates the name,
so any client can write into any workspace's caches on those workers,
and what a step reads from a cache may reach a result that every workspace reuses.
Turn it on only where every client is trusted as much as the one you trust least.

## Workspaces and owners

A cache belongs to its workspace: it is kept by the workspace's name and the cache's label,
and apart for each owner and group and each [environment](#the-environment),
so workspaces named differently never share one, and renaming a workspace mounts the caches of the new name,
empty unless a workspace of that name used them, while still reusing its results.
A result's provenance records each cache its attempt mounted, whether it was given empty,
and, for a workspace's cache, its environment's image ID, as a `sha256:` digest, or `scratch/` and the platform.
The caches that an earlier Vamos kept, before environments, aren't mounted again,
and stay on disk until a standalone `vamos prune`.
Results that it built with them are still reused, since no key changed:
if one may have come from a cache shared across environments, recover as [naming an environment](#the-environment)
describes, or run a standalone `vamos prune`.
Only a named workspace can mount caches:
a target that mounts one fails to load in a workspace whose `WORKSPACE` file gives no name,
saying that the workspace needs one.
Declaring a `tool_cache()` that no target mounts is allowed.
See [naming a workspace](../configuration.md#naming-a-workspace).

The cache's directory is owned by `owner` and `group`, given as decimal user and group IDs from 0 to 4294967294,
both or neither; a name is refused, since it can mean a different ID in each image.
`None` for either is the same as leaving it out, so that a function can pass on its own defaults.
Give them when the steps that use the cache run as another user than root.
A cache is kept apart for each owner and group,
so changing them starts the cache empty and changing them back finds what it held.
The cache's mount point in the container takes the cache's owner and group,
and any parent directory that Vamos creates for it belongs to the user the image runs as,
as `workdir()` would make it.

## Paths

A cache's path, the rule's or a mount's, is a literal absolute path in clean form, without `$`, and not `/`.
It can't be at or beneath `/dev`, `/proc` or `/sys`, which buildah mounts itself,
nor at, beneath or above `/etc/hosts`, `/etc/hostname`, `/etc/resolv.conf`, `/run/.containerenv`, `/run/secrets`
or `/etc/crypto-policies`, which buildah may bind into a `run()` step.
Loading refuses two mounts of a target at one path or nested within each other, one cache mounted twice,
a secret's file at, within or above a cache,
an `add()` destination or `workdir()` within a cache, and a task's `source` within one.
The paths a variable or a symbolic link decides are checked as the target runs:
a path the image already holds files at, a step that moves a cache's path or puts something at it,
a cache's path that a step couldn't follow, such as through a link to `/absent/../real` when `/absent` is missing,
and a working directory, `add()` destination, secret or `source` that resolves into a cache
each fail the target.

The executor creates a cache's mount point, and its missing parents, just before the first `run()` step,
so the parents exist from then on:

- A `run()` step that makes a cache's parent itself, as `git clone <url> /app` does with a cache at `/app/.cache`,
  fails; make the parent in an earlier step, or mount the cache elsewhere.
- A tool that deletes and remakes a directory holding a cache fails, as `npm ci` does with `node_modules`;
  mount the cache outside such a directory.
- A layer leaves an empty directory at each cache path in its image,
  so a target built on it can't mount a cache at a path above one where its base mounted a cache;
  mount the cache beside it instead.

Tool caches need buildah's chroot isolation, which Vamos's image sets:
a target that mounts caches under another isolation, such as `BUILDAH_ISOLATION=oci`, fails before its steps,
while one that mounts none builds as before.
On a FIPS host, an image whose `/usr/share/crypto-policies/back-ends/FIPS` links to where a cache's mount point will
be makes buildah bind its FIPS files once the mount point exists, which changes what the target's steps see;
keep such links away from a cache's path.
