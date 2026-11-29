---
title: "Architecture"
description: "The three build phases, target kinds, target identity across phases, and the client/executor boundary."
---

This document introduces Vamos's top-level architecture: the three phases of a command, the kinds of targets a build
produces, how target identity changes between phases, and how the client and executor are separated.

Vamos evaluates Starlark `BUILD` projects and builds OCI container images using the buildah library directly.
It does not generate Dockerfiles or invoke Docker or buildah command-line executables to build targets:
Docker is a destination for built images, not the build engine.

## Phases

Every command runs across three phases, coordinated by [cli](../../internal/cli/doc.go):

| Phase | Placement | Owner | Boundary |
| --- | --- | --- | --- |
| Load | Client | [load](../../internal/load/doc.go) | Project files and Starlark evaluate into a graph and captured sources |
| Run | Executor | [run](../../internal/run/doc.go) | Cached graph and sources execute into images or task output trees |
| Finish | Client or executor | [finish](../../internal/finish/doc.go) | Completed artifacts reach requested destinations |

The following diagram shows how a build progresses through the three phases and what crosses between them.

```mermaid
flowchart LR
    subgraph load["Load (client)"]
        direction TB
        declare["<i>Declare</i><hr/>BUILD files"] --> configure["<i>Configure</i><hr/>targets × configurations"]
        configure --> lower["<i>Lower</i><hr/>graph nodes"]
        lower --> capture["<i>Capture</i><hr/>glob sources"]
    end
    subgraph run["Run (executor)"]
        direction TB
        resolve["Resolve pulls"] --> targets["Run targets<br/>in dependency order"]
    end
    subgraph finish["Finish (client or executor)"]
        direction TB
        deliver["Deliver to<br/>destination"]
    end
    load -- "graph blob +<br/>source trees" --> run
    run -- "results" --> finish
```

Load produces the build plan in four stages before handing off to the executor:

1. **Declare**: lazily evaluates each needed `BUILD` file to record its target declarations without resolving
   dependencies yet.
   Packages and targets not transitively required by the command are never loaded; the single workspace-wide scan is
   `vamos update`, which traverses all packages to refresh lockfile pins.
2. **Configure**: evaluates each reachable target under each [configuration](../user/reference/configuration.md)—its
   target platform and parameter values (for example, `linux/amd64` vs `linux/arm64`, or different `params` passed
   through `dep()`).
   Evaluating a target's attributes under a configuration reveals its dependencies, loading referenced `BUILD` files on
   demand.
3. **Lower**: turns each configured target into a plain-data node in the serialized execution graph, attaching any
   pinned base image digests from `vamos.lock`.
4. **Capture**: reads every `glob()`'s matched files from disk, stores them as immutable file trees in the content
   store, and records only each tree's content digest in the graph.
   Because `add()` steps read only these load-time snapshots, editing a file mid-build does not affect a running build
   or break the match between action keys and executed inputs.

The serialized graph and the content store form the boundary between load and run.
No Starlark values, open file descriptors, or in-memory loader structures cross to the executor,
so the executor never needs access to the project workspace.

## Target kinds and outputs

The [fundamentals](../user/fundamentals.md) introduce four core rules: `glob`, `pull`, `layer`, and `task`.
Together with [`image_index`](../user/reference/build/image-index.md) for multi-platform images,
each maps to a node kind in the graph, split between load and run according to where its artifact is produced:

```mermaid
flowchart LR
    subgraph loadk["Resolved in Load (client)"]
        glob["glob"] --> srctree[("<i>content store</i><hr/>source tree")]
    end
    subgraph runk["Executed in Run (executor)"]
        pull["pull"] --> img1[("<i>container store</i><hr/>base image")]
        layer["layer"] --> img2[("<i>container store</i><hr/>built image")]
        task["task"] --> tree[("<i>content store</i><hr/>output tree")]
        task -. "container discarded" .-> gone(("∅"))
        index["image_index"] --> idx[("<i>container store</i><hr/>image index")]
    end
    loadk ~~~ runk
```

- A **`glob`** is evaluated during load: its matched files are stored in the content store and referenced in the graph
  solely by content hash, so the executor never reads the workspace.
- A **`pull`** resolves and caches an upstream base image in the container store.
- A **`layer`** builds a container filesystem layer and saves the resulting image in the container store.
- A **`task`** runs commands in an ephemeral container, discards the container when done,
  and stores only the selected output files as a tree in the content store.
- An **`image_index`** combines multiple platform-specific images into a multi-platform OCI index.

How these artifacts are named, validated, and cached is detailed in [Storage and identity](storage.md).

## Target identity across phases

During load, a target is identified by its label (`//dir:name`) paired with its configuration
(`load.confLabel` in [config.go](../../internal/load/config.go)):
when two dependencies reference the same rule under different configurations,
the loader evaluates it once per configuration and emits two distinct nodes in the [graph](../../internal/graph/doc.go).

Once loading completes, execution ignores target labels and graph positions:
targets are identified strictly by content address and action key,
as detailed in [Storage and identity](storage.md#identities).

## Client and executor

By default, the client runs the executor in-process.
Even within one process, the client talks to the executor only through the `api.Executor` interface
and the `cache.ContentStore` interface.

```mermaid
flowchart TB
    main["main<br/>re-exec, run command, report error"] --> cli
    cli["cli<br/>commands and phases"]
    load["load<br/>Starlark → graph"]

    subgraph localexec["Local executor (same process)"]
        local["run.Local<br/>api.Executor"]
        lsched["sched<br/>Scheduler, Sharing, Jobs"]
        runner["run.localRunner<br/>buildah"]
        dir[("cache.Directory")]
        cstore[("container store")]
    end

    finish["finish<br/>delivery"]

    cli --> load
    cli --> local
    cli --> finish
    local --> lsched --> runner
    runner --> cstore
    lsched --> dir
```

Keeping the client/executor contract self-contained lets Vamos swap the local executor for a remote one
without changing how loading, scheduling, or delivery are modeled:

- **Local execution** runs `run.Local` in-process, backed by `sched` and a `localRunner` that calls buildah directly.
- **Remote execution** replaces `run.Local` with an HTTP client talking to a coordinator,
  which runs the same `sched` engine over a pool of worker nodes.

The core design pages that follow describe single-machine execution.
Distributed execution and every way it extends or differs from local execution are covered together in
[Remote execution](remote-execution.md).
