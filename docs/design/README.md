---
title: "Vamos design"
description: "How Vamos is structured, the boundaries between its components and the decisions behind them, in reading order."
---

Vamos evaluates Starlark `BUILD` files on the client to produce a dependency graph,
executes that graph using the buildah library on an executor,
and pushes images or writes files.
The executor runs either locally within the client process or remotely as a coordinator distributing actions to workers.

This diagram follows a build through its three phases: load, build and finish.
It shows two of the ways a build can finish: push to a registry, or write files locally.
Vamos can also save an image archive and load into Docker.

```mermaid
---
config:
  themeVariables:
    dropShadow: none
  sequence:
    mirrorActors: false
---
sequenceDiagram
   actor client as Client
   participant disk@{ "type" : "database" } as Local disk
   participant storage@{ "type" : "database" } as Vamos storage<br/>(local or remote)
   participant exec@{ "type" : "control" } as Executor<br/>(local or remote)
   participant registry@{ "type" : "database" } as Remote registry

   rect rgba(127, 127, 127, 0.1)
      Note over client, registry: Load
      client->>disk: Read BUILD and sources
      activate client
      client->>storage: Store graph and sources
      deactivate client
   end
   rect rgba(127, 127, 127, 0.1)
      Note over client, registry: Build
      client->>+exec: Submit job
      exec->>storage: Read graph and sources
      exec->>registry: Read source images
      exec->>storage: Store built images
      exec->>storage: Store generated files
      exec-->>-client: Outcome
   end
   rect rgba(127, 127, 127, 0.1)
      Note over client, registry: Finish: Push to registry
      client->>+exec: Submit push job
      exec->>registry: Push images and tags
      exec-->>-client: Outcome
   end
   rect rgba(127, 127, 127, 0.1)
      Note over client, registry: Finish: Save generated files locally
      client->>storage: Read files
      activate client
      client->>disk: Write files
      deactivate client
   end
```

## Reading order

The design documents build progressively from top to bottom.
The core pages describe single-machine execution first, without distributed or telemetry details;
remote execution and observability each layer on top in a dedicated page.

### Core build model

1. [Architecture](architecture.md): Start here.
   Introduces the three phases (load, run, finish), the four target kinds, target identity across phases,
   and the client/executor boundary.
2. [Storage and identity](storage.md):
   Explains the four stores (content, record, container, and tool caches), action keys, image identity,
   lockfile pins, target history, and local pruning.
3. [Container builds and delivery](container-builds.md):
   Covers lazy loading and source snapshots, platforms and emulation,
   and delivering images and task outputs to Docker, archives, registries, and directories.
4. [Client/executor protocol](execution-protocol.md):
   Defines the `api.Executor` boundary contract, job types, and the end-to-end local build sequence.
5. [Scheduling and concurrency](scheduling.md):
   Details graph traversal, attempt sharing across concurrent jobs, job lifecycles and cancellation,
   and callback concurrency rules.

### Scaling out and operating

1. [Remote execution](remote-execution.md):
   Layers distributed coordinator and worker execution onto the core model:
   the shared cache registry and pull-through proxy, every behavioral difference from local execution,
   HTTP transport and recovery, worker leases and monotonic fencing, worker tool caches and cache epochs,
   crash journaling, and Kubernetes deployment.
2. [Observability](observability.md):
   Covers both built-in build traces (`--trace`, stored job manifests, attempt traces, and clock alignment)
   and coordinator OpenTelemetry export (hook points, derived IDs, sampling, links, and metrics).

### Codebase and distribution

1. [Package layering](package-layering.md):
   Maps the internal Go package hierarchy, enforced import boundaries,
   and the pipeline for extending the build language.
2. [Releases](releases.md):
   Documents the multi-architecture release pipeline, glibc portability requirements,
   and the installer script.

## Documentation ownership

Vamos documentation follows strict ownership boundaries:

- Go symbol contracts are documented in doc comments directly above declarations.
- Package-level invariants, lifecycles, and navigation are documented in each package's `doc.go`.
- Cross-package interactions, data models, and architectural decisions are documented here in `docs/design/`.
- Contributor workflows, testing instructions, and validation steps are indexed in [AGENTS.md](../../AGENTS.md).
