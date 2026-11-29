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
        declare["Declare<br/>evaluate BUILD files"] --> configure["Configure<br/>targets × configurations"]
        configure --> lower["Lower<br/>graph nodes"]
        lower --> capture["Capture<br/>glob sources"]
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

The serialized graph and the content store form the boundary between load and run.
No Starlark values, open file descriptors, or in-memory loader structures cross this boundary.
Because the executor operates solely on self-contained graphs and content-addressed blobs,
it never needs access to the project workspace.

## Target kinds and outputs

A build graph consists of four target kinds, each producing a distinct artifact with its own lifetime:

```mermaid
flowchart LR
    pull["pull"] --> img1[("base image in the<br/>container store")]
    layer["layer"] --> img2[("built image in the container store,<br/>outliving the job")]
    task["task"] --> tree[("file tree in the<br/>content store")]
    task -. "container discarded" .-> gone(("∅"))
    index["index"] --> idx[["images for<br/>several platforms"]]
```

- A **pull** resolves and caches an upstream base image in the container store.
- A **layer** builds a container filesystem layer and saves the resulting image in the container store,
  where it persists beyond the job.
- A **task** runs commands in an ephemeral container, discards the container when done,
  and stores only the selected output files as a tree in the content store.
- An **index** combines multiple platform-specific images into a multi-platform OCI index.

How these artifacts are named, validated, and cached is detailed in [Storage and identity](storage.md).

## Target identity across phases

Vamos distinguishes between two kinds of package:

- A **BUILD package** is a directory in a project workspace containing a `BUILD` file, addressed as `//dir:name`.
- A **Go package** is an internal Go subsystem, such as `internal/sched`.

During load, a target's identity combines its label and its configuration:
if two targets depend on the same rule under different build configurations,
the loader constructs two distinct nodes in the graph.
Loader identity is tracked by `load.confLabel` in [config.go](../../internal/load/config.go),
and the serialized execution graph is owned by [graph](../../internal/graph/doc.go).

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

    subgraph clientside["Client"]
        cli["cli<br/>commands and phases"]
        load["load<br/>Starlark → graph"]
        finish["finish<br/>delivery"]
    end

    subgraph localexec["Local executor (same process)"]
        local["run.Local<br/>api.Executor"]
        lsched["sched<br/>Scheduler, Sharing, Jobs"]
        runner["run.localRunner<br/>buildah"]
        dir[("cache.Directory")]
        cstore[("container store")]
    end

    cli --> load
    cli --> finish
    cli --> local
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
