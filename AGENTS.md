# Vamos contributor index

Read the routes relevant to the change before editing.

| Task or path | Read |
| --- | --- |
| CLI usage and BUILD language | [docs/user/README.md](docs/user/README.md) |
| Any code change: workflow, errors, dependencies | [.agents/kb/development.md](.agents/kb/development.md) |
| Validation and test design | [.agents/kb/testing.md](.agents/kb/testing.md) |
| Behavior specifications: `internal/features/`, features, rules and scenarios | [.agents/kb/testing.md](.agents/kb/testing.md) |
| Manual build, destination, example and release checks | [.agents/kb/smoke-checks.md](.agents/kb/smoke-checks.md) |
| Building and checking Vamos with Vamos: the root `BUILD` and `WORKSPACE` | [.agents/kb/self-build.md](.agents/kb/self-build.md) |
| Documentation changes and `doc.go` template | [.agents/kb/documentation.md](.agents/kb/documentation.md) |
| Documentation site, `docs/site/` | [.agents/kb/documentation.md](.agents/kb/documentation.md) |
| Design: components, boundaries, interactions and why, `docs/developer/` | [docs/developer/README.md](docs/developer/README.md), [.agents/kb/documentation.md](.agents/kb/documentation.md#design-documents) |
| Phase boundaries, target kinds and client/executor split | [docs/developer/architecture.md](docs/developer/architecture.md), [.agents/kb/architecture.md](.agents/kb/architecture.md) |
| Cache identity, tool caches and local pruning | [docs/developer/storage.md](docs/developer/storage.md), [.agents/kb/storage.md](.agents/kb/storage.md) |
| Container lifecycle, platforms, delivery | [docs/developer/container-builds.md](docs/developer/container-builds.md), [.agents/kb/container-builds.md](.agents/kb/container-builds.md) |
| Client/executor protocol and job execution | [docs/developer/execution-protocol.md](docs/developer/execution-protocol.md), [.agents/kb/architecture.md](.agents/kb/architecture.md) |
| Scheduling, attempt sharing, concurrency | [docs/developer/scheduling.md](docs/developer/scheduling.md), [.agents/kb/concurrency-model.md](.agents/kb/concurrency-model.md) |
| Remote execution, cache epochs, `remote/`, Helm chart | [docs/developer/remote-execution.md](docs/developer/remote-execution.md), [.agents/kb/remote-environment.md](.agents/kb/remote-environment.md) |
| Tracing, OpenTelemetry export, `TRACEPARENT`, metrics | [docs/developer/observability.md](docs/developer/observability.md), [internal/telemetry/doc.go](internal/telemetry/doc.go) |
| Package dependencies, imports and new steps | [docs/developer/package-layering.md](docs/developer/package-layering.md), [.agents/kb/architecture.md](.agents/kb/architecture.md) |
| Updating dependencies, lockfiles, image tags and the devcontainer's tools | [.claude/skills/update-dependencies/SKILL.md](.claude/skills/update-dependencies/SKILL.md) |
| Continuous integration, `check.yml` | [.agents/kb/testing.md](.agents/kb/testing.md), [scripts/check](scripts/check) |
| Releases, `release.yml`, `install.sh` | [docs/developer/releases.md](docs/developer/releases.md), [.agents/kb/remote-environment.md](.agents/kb/remote-environment.md#releases), [docs/user/install/](docs/user/install/README.md) |
| Root startup / `main.go` | [doc.go](doc.go) |
| `internal/api/` | [internal/api/doc.go](internal/api/doc.go) |
| `internal/cli/` | [internal/cli/doc.go](internal/cli/doc.go) |
| `internal/load/` | [internal/load/doc.go](internal/load/doc.go) |
| `internal/graph/` | [internal/graph/doc.go](internal/graph/doc.go) |
| `internal/sched/` | [internal/sched/doc.go](internal/sched/doc.go) |
| `internal/coord/` | [internal/coord/doc.go](internal/coord/doc.go) |
| `internal/worker/` | [internal/worker/doc.go](internal/worker/doc.go) |
| `internal/run/` | [internal/run/doc.go](internal/run/doc.go) |
| `internal/finish/` | [internal/finish/doc.go](internal/finish/doc.go) |
| `internal/cache/` | [internal/cache/doc.go](internal/cache/doc.go) |
| `internal/fileset/` | [internal/fileset/doc.go](internal/fileset/doc.go) |
| `internal/tracing/` | [internal/tracing/doc.go](internal/tracing/doc.go) |
| `internal/transfer/` | [internal/transfer/doc.go](internal/transfer/doc.go) |
| `internal/testenv/` | [internal/testenv/doc.go](internal/testenv/doc.go) |
| `internal/remote/` | [internal/remote/doc.go](internal/remote/doc.go) |
| `internal/telemetry/` | [internal/telemetry/doc.go](internal/telemetry/doc.go) |
| Example projects and their own checks | [.agents/kb/development.md](.agents/kb/development.md) |
| Go example payload | [examples/golang-cli/doc.go](examples/golang-cli/doc.go) |
