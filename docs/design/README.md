---
title: "Vamos design"
description: "How Vamos is structured, the boundaries between its components and the decisions behind them, in reading order."
---

Vamos evaluates Starlark `BUILD` files on the client to produce a dependency graph,
executes that graph using the buildah library on an executor,
and delivers the results to the destinations the command names.
The executor runs either locally within the client process or remotely as a coordinator distributing actions to workers.

This diagram follows a build through its three phases: load, build and finish.
It shows two of the ways a build can finish: push to a registry, or save files locally.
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
      Note over client, registry: Finish: Write generated files locally
      client->>storage: Read files
      activate client
      client->>disk: Write files
      deactivate client
   end
```

## Reading order

The design documents build progressively on one another:

1. [Architecture](architecture.md): Start here.
   Introduces the three execution phases (load, run, finish), the client and executor components,
   and the progression of target identity across phases.
2. [Client/executor protocol](execution-protocol.md):
   Details the API boundary between clients and executors, job submission lifecycles,
   event streams, and specialized push, publication, and export jobs.
3. [Package layering](package-layering.md):
   Documents the internal Go package dependency hierarchy, architectural boundary rules,
   and the pipeline for extending the build language.
4. [Scheduling and concurrency](scheduling.md):
   Explains how the scheduler traverses target dependency graphs, deduplicates in-flight execution attempts,
   streams events to clients, and coordinates concurrency locks.
5. [Storage and identity](storage.md):
   Details the three storage layers, artifact identity calculations, action keys,
   lockfile pin resolution, and cache eviction.
6. [Container builds and delivery](container-builds.md):
   Covers target execution lifecycles, execution platform selection, foreign architecture emulation,
   and delivering build artifacts to registries, Docker daemons, or filesystem directories.
7. [Remote execution](remote-execution.md):
   Describes distributed builds across coordinator and worker pools, HTTP transport,
   attempt leasing and worker fencing, and Kubernetes deployment.
8. [Observability](observability.md):
   Explains how a coordinator exports each job's trace over OpenTelemetry, from the spans it stores,
   how IDs are derived, sampling, links, and what isn't exported.
9. [Releases](releases.md):
   Documents the multi-platform build pipeline, packaging invariants, glibc portability requirements,
   and the installer script.

## Documentation ownership

Vamos documentation follows strict ownership boundaries:

- Go symbol contracts are documented in doc comments directly above declarations.
- Package-level invariants, lifecycles, and navigation are documented in each package's `doc.go`.
- Cross-package interactions, data models, and architectural decisions are documented here in `docs/design/`.
- Contributor workflows, testing instructions, and validation steps are indexed in [AGENTS.md](../../AGENTS.md).
