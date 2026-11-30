---
title: "Package layering and dependencies"
description: "The internal Go package hierarchy, enforced import boundaries, and how to add a step to the build language."
---

This document maps the components covered in the preceding design pages onto Vamos's internal Go packages:
the permitted import hierarchy, the boundary rules enforced by tests,
and the four-package pipeline for extending the build language.

## Package dependencies

Strict package import rules isolate heavy runtime dependencies
(such as buildah, container storage, Starlark, and the OpenTelemetry SDK)
to the subsystems that actually require them.

The following diagram shows permitted direct dependencies among internal packages,
omitting transitive edges as well as edges to the foundational `cache` and `tracing` packages for clarity.
Neither foundational package is imported everywhere:
`TestImportRules` restricts `fileset` to `[cache]` and `graph` to `[fileset, cache]`, so neither may import `tracing`.

```mermaid
flowchart TB
    main --> cli

    cli --> load & finish & coord & worker

    subgraph clientpkgs["Client side"]
        load
        finish
    end

    subgraph execpkgs["Execution"]
        worker --> run
        run --> remote
        run --> transfer
        coord --> remote
        remote --> sched
    end

    subgraph contract["Shared contract"]
        sched --> api
        api --> graphpkg["graph"]
        graphpkg --> fileset
        transfer
    end

    subgraph foundation["Foundational utilities"]
        cache
        tracing
    end

    telemetry

    cli --> telemetry
    coord --> telemetry
    finish --> api
    finish --> transfer
    load --> graphpkg
    contract ~~~ foundation
```

## Architectural boundaries and verification

Import rules are enforced automatically by [TestImportRules](../../internal/deps_test.go),
which fails if any package introduces an unauthorized direct or transitive dependency:

| Boundary | Rationale |
| --- | --- |
| `load` imports neither `buildah`, container storage, `run`, nor `finish` | Target loading can run on lightweight hosts where buildah is unavailable |
| `run` and `worker` import neither Starlark, `load`, nor `finish`, and `worker` does not import `cli` | Executors operate solely on serialized graphs and content addresses; workers stay independent of the CLI |
| `api`, `sched`, `remote`, and `coord` import neither `buildah`, container storage, nor Starlark | Protocols, scheduling, and coordination stay decoupled from container runtimes and BUILD evaluation |
| `finish` imports neither `buildah`, container storage, `load`, nor `run` | Delivery consumes completed results rather than loader or executor internals |
| `cache` and `tracing` import no other internal packages | Foundational utilities remain dependency-free |
| `telemetry` imports only `tracing` of Vamos's packages, and neither `buildah`, container storage, nor Starlark | Telemetry translates stored spans into OpenTelemetry without depending on build execution |
| `sched`, `api`, and `tracing` import neither OpenTelemetry nor `telemetry`; `remote` does not import the OpenTelemetry SDK | OpenTelemetry's SDK stays isolated in `telemetry`, keeping the executor contract and local executor free of it |

The root entry point [main.go](../../main.go)
handles process re-execution initialization, CLI dispatch, and root error reporting;
all subsystem implementation lives under `internal/`.
Sample modules under [examples/](../../examples/) are independent test workspaces outside the internal package graph.

## Extending the build language

Adding a build step spans four packages, following the pipeline from Starlark evaluation to buildah execution:

```mermaid
flowchart LR
    step["load/step.go<br/>Starlark value and lowering"] --> graphpkg["graph<br/>encoded form and validation"]
    graphpkg --> sched["sched<br/>keyed form in the Action"]
    sched --> run["run<br/>execution with buildah"]
    graphpkg -. "graph.Version" .- gv(["graph compatibility"])
    sched -. "sched.ActionVersion" .- av(["cache compatibility"])
```

Two independent version numbers guard compatibility across upgrades:

- `graph.Version` increments when the serialized graph format or validation rules change,
  preventing an executor from misinterpreting a graph produced by a newer client.
- `sched.ActionVersion` increments when action key inputs or step execution semantics change,
  invalidating stale cached results so old outputs are not reused under new behavior.
