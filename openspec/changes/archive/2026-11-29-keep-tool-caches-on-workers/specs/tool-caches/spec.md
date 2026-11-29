# Spec Delta

## MODIFIED Requirements

### Requirement: An executor may give any cache empty

Every executor SHALL mount a directory at each of a target's cache paths, but MAY give any cache empty,
and a build SHALL succeed either way.
A coordinator's worker started without `--tool-caches` SHALL give every cache empty,
and so SHALL a worker paired with a coordinator from before workers kept caches.
The local executor of a standalone build, one not serving `vamos coordinator --local`,
SHALL give each attempt it starts the workspace's cache as earlier builds with the same owner, group,
ID mappings and environment image left it since the last standalone prune, unless the build passes `--no-tool-caches`.

#### Scenario: A remote build gives every cache empty

- **GIVEN** a coordinator with one worker started without `--tool-caches`,
  and a workspace named `com.acme.shop` whose task `probe` mounts a cache at `/cache`,
  lists it and writes a file there named by a parameter
- **WHEN** I build `probe` on the coordinator with the parameter `one`, and then with `two`
- **THEN** both succeed and neither build's step lists anything in `/cache`

### Requirement: Provenance records the caches an attempt mounted

A result's provenance SHALL record the label of each cache its attempt mounted, whether the executor gave it empty, and,
for a workspace's cache, the image ID of the environment it was kept apart for, as a canonical `sha256:` digest,
or `scratch/` followed by the normalized platform for a target on scratch.
Given empty means that the attempt mounted an empty directory of its own rather than the workspace's cache,
for any reason, as under `--no-tool-caches`,
on a worker started without `--tool-caches` and under `vamos coordinator --local`;
such a cache SHALL be recorded with no environment.
A workspace's cache created for the attempt SHALL be recorded as not given empty.
The action record SHALL keep the provenance of the attempt that made it, so a job that joins an attempt,
or reuses a result, SHALL see the provenance of the attempt that made it,
so a result made before environments were recorded SHALL keep its provenance without one.
This record SHALL be outside the key, as the rest of provenance is.

#### Scenario: A clean build's provenance

- **GIVEN** a workspace named `com.acme.shop` whose `tools` package declares `tool_cache(name = "go-build",
  path = "/cache/go-build")`, and whose task `build`, based on `busybox`,
  mounts `//tools:go-build` and has a `run()` step
- **WHEN** I build `build` with `--no-tool-caches`
- **THEN** its result's provenance records `//tools:go-build` as given empty, with no environment

#### Scenario: Provenance names the environment's image

- **GIVEN** a workspace named `com.acme.shop` whose `tools` package declares `tool_cache(name = "go-build",
  path = "/cache/go-build")` and a layer `tools`, which is built, and whose task `build`,
  based on a layer based on `//tools:tools`, has `tool_caches = [mount("//tools:go-build",
  environment = "//tools:tools")]`
- **WHEN** I build `build`
- **THEN** its result's provenance records `//tools:go-build` with the image ID of `//tools:tools`,
  as a `sha256:` digest

#### Scenario: A worker's provenance names the environment's image

- **GIVEN** a coordinator with one worker started with `--tool-caches`,
  and a workspace named `com.acme.shop` whose `tools` package declares `tool_cache(name = "go-build",
  path = "/cache/go-build")` and a layer `tools`, and whose task `build`, based on a layer based on `//tools:tools`,
  has `tool_caches = [mount("//tools:go-build", environment = "//tools:tools")]`
- **WHEN** I build `build` on the coordinator
- **THEN** its result's provenance records `//tools:go-build` as not given empty, with the image ID of `//tools:tools`,
  as a `sha256:` digest

### Requirement: A cache is kept apart for each environment

When an attempt it starts mounts a workspace's cache, a standalone local executor,
or a worker started with `--tool-caches`,
SHALL give each mount the cache kept apart for that mount's environment image: the image of the target its `environment`
names,
the nearest configuration of it among the mounting target's bases, never the target itself,
or else the mounting target's base image.
An environment image that has not used a cache SHALL find it empty, and one that used it before SHALL find what it left.

#### Scenario: Targets on different bases keep apart

- **GIVEN** a workspace named `com.acme.shop` that declares `tool_cache(name = "tool", path = "/cache")`,
  two layers `alpha` and `beta` of different images,
  and tasks `on-alpha` based on `alpha` and `on-beta` based on `beta`, each with `tool_caches = [mount("tool")]`,
  whose step lists `/cache` and writes a file there named by a parameter
- **WHEN** I build `on-alpha` with the parameter `one`, then `on-beta` with `two`, then `on-alpha` with `three`
- **THEN** `on-beta`'s step lists nothing, and the last build's step lists `one` and not `two`

#### Scenario: A source change keeps a named environment's cache

- **GIVEN** a workspace named `com.acme.shop` that declares `tool_cache(name = "tool", path = "/cache")`,
  a layer `tools`, a layer `source` based on `tools` that adds a glob of the project's files,
  and a task `probe` based on `source` with `tool_caches = [mount("tool", environment = "tools")]`,
  whose step lists `/cache` and writes a file there named by a parameter,
  and that has built `probe` with the parameter `one`
- **WHEN** a file the glob selects is changed
- **AND** I build `probe` with the parameter `two`
- **THEN** the step lists the file `one`

#### Scenario: A source change in the base gives the default environment's cache empty

- **GIVEN** the workspace of the scenario "A source change keeps a named environment's cache",
  but with `probe`'s `tool_caches = [mount("tool")]`, and that has built `probe` with the parameter `one`
- **WHEN** a file the glob selects is changed
- **AND** I build `probe` with the parameter `two`
- **THEN** the step lists nothing in `/cache`

#### Scenario: A changed environment gives the cache empty

- **GIVEN** a workspace named `com.acme.shop` that declares `tool_cache(name = "tool", path = "/cache")`,
  and whose task `probe`, based on a layer `source` based on a layer `tools`, mounts it with `environment = "tools"`,
  lists it and writes a file there named by a parameter, and that has built `probe` with the parameter `one`
- **WHEN** the BUILD file is changed to add a step to `tools` that writes a file into its image
- **AND** I build `probe` with the parameter `two`
- **THEN** the step lists nothing in `/cache`

#### Scenario: A pull names the environment

- **GIVEN** a workspace named `com.acme.shop` that declares `tool_cache(name = "tool", path = "/cache")`, a pull `base`,
  a layer `deps` based on it, and a task `probe` based on `deps` with `tool_caches = [mount("tool",
  environment = "base")]`, whose step lists `/cache` and writes a file there named by a parameter,
  and that has built `probe` with the parameter `one`
- **WHEN** the BUILD file is changed to add a step to `deps`
- **AND** I build `probe` with the parameter `two`
- **THEN** the step lists the file `one`

#### Scenario: A worker keeps a cache apart for each environment

- **GIVEN** a coordinator with one worker started with `--tool-caches`,
  and the workspace of the scenario "Targets on different bases keep apart"
- **WHEN** I build `on-alpha` on the coordinator with the parameter `one`, then `on-beta` with `two`,
  then `on-alpha` with `three`
- **THEN** `on-beta`'s step lists nothing, and the last build's step lists `one` and not `two`

### Requirement: A local coordinator's prune leaves tool caches

`vamos prune` on `vamos coordinator --local` SHALL neither delete,
move nor count the persistent caches of standalone builds that share its store,
nor delete what an earlier standalone prune left to delete.

#### Scenario: Pruning a local coordinator keeps a standalone build's cache

- **GIVEN** a workspace named `com.acme.shop` whose task `probe` mounts a cache at `/cache`,
  lists it and writes a file there named by a parameter,
  and that has built `probe` with the parameter `one` without a coordinator
- **WHEN** I prune `vamos coordinator --local` on the same store
- **AND** I build `probe` with the parameter `two` without a coordinator
- **THEN** the prune's report counts no tool caches, and the step lists the file `one`

## ADDED Requirements

### Requirement: A worker started with --tool-caches keeps each workspace's caches

A worker started with `--tool-caches` SHALL give each attempt it runs the workspace's cache
as earlier attempts on that worker,
with the same owner, group, ID mappings and environment image, left it since the coordinator's last prune,
whenever the coordinator names that prune and the cache's environment to it,
and the worker can write and repair the cache and is not setting it aside, unless the build passes `--no-tool-caches`.

#### Scenario: A worker keeps a cache between builds

- **GIVEN** a coordinator with one worker started with `--tool-caches`,
  and a workspace named `com.acme.shop` whose task `probe` mounts a cache at `/cache`,
  lists it and writes a file there named by a parameter
- **WHEN** I build `probe` on the coordinator with the parameter `one`, and then with `two`
- **THEN** both succeed, the first build's step lists nothing in `/cache`, and the second's lists the file `one`

#### Scenario: A clean build on a worker leaves the cache

- **GIVEN** a coordinator with one worker started with `--tool-caches`,
  and a workspace named `com.acme.shop` whose task `probe` mounts a cache at `/cache`,
  lists it and writes a file there named by a parameter,
  and that has built `probe` on the coordinator with the parameter `one`
- **WHEN** I build `probe` on the coordinator with the parameter `two` and `--no-tool-caches`
- **AND** I build `probe` on the coordinator with the parameter `three`
- **THEN** the second build's step lists nothing in `/cache`, and the last build's lists the file `one` and not `two`

### Requirement: A worker gives a request without a valid workspace name empty caches

A worker started with `--tool-caches` SHALL give every cache empty to an attempt whose request names no workspace,
or a name that breaks the rules a workspace name follows, and SHALL NOT fail the attempt for it,
so that a request builds the same on every worker of a pool, whichever switch each was started with.

#### Scenario: An API request without a workspace name on a caching worker

- **GIVEN** a coordinator with one worker started with `--tool-caches`,
  and a graph request with no workspace name whose graph has a task `probe` that mounts a cache at `/cache`,
  lists it and writes a file there named by a parameter
- **WHEN** the request is sent to the coordinator with the parameter `one`, and then with `two`
- **THEN** both jobs succeed and neither step lists anything in `/cache`

### Requirement: A coordinator's prune gives workers' caches empty

After `vamos prune` on a coordinator succeeds,
every worker started with `--tool-caches` SHALL give the attempts it then runs caches that hold nothing written before
the prune,
whether or not the worker was running during it, unless the record store is restored to a state from before it.
The prune's report SHALL NOT count tool caches, since the coordinator removes none itself.

#### Scenario: A build after a coordinator prune starts with empty caches

- **GIVEN** a coordinator with one worker started with `--tool-caches`,
  and a workspace named `com.acme.shop` whose task `probe` mounts a cache at `/cache`,
  lists it and writes a file there named by a parameter,
  and that has built `probe` on the coordinator with the parameter `one`
- **WHEN** I prune the coordinator
- **AND** I build `probe` on the coordinator with the parameter `two`, and then with `three`
- **THEN** the prune's report counts no tool caches, the first build after it lists nothing in `/cache`,
  and the second lists the file `two` and not `one`

#### Scenario: A worker that was stopped during the prune starts with empty caches

- **GIVEN** the build of the scenario "A build after a coordinator prune starts with empty caches" before the prune
- **WHEN** the worker is stopped, the coordinator is pruned, and the worker is started again with `--tool-caches`
- **AND** I build `probe` on the coordinator with the parameter `two`
- **THEN** the build's step lists nothing in `/cache`
