---
title: "vamos worker"
description: "Running a build worker managed by a coordinator."
---

```sh
vamos worker --coordinator http://coordinator:8080 --capacity 2
```

Runs a worker daemon that executes target build attempts assigned by a coordinator.
Each target attempt runs inside an isolated cgroup and chroot environment.

| Flag | Description | Default |
| --- | --- | --- |
| `--coordinator <URL>` | URL of the coordinator to register with | Required |
| `--capacity <n>` | Maximum concurrent target attempts to execute | `1` |
| `--tool-caches` | Keep each workspace's [tool caches](../build/tool-cache.md) between attempts | Off |

## Tool caches

Without `--tool-caches`, a worker gives every tool cache empty, as `--no-tool-caches` does.
With it, the worker keeps each workspace's caches in its build cache directory, beside its container store,
and gives each attempt the cache that earlier attempts on the same worker left,
kept apart by workspace, label, owner, group, ID mappings and environment image, as a standalone build's are.
Caches are the worker's own: attempts on other workers of the pool never see them,
and the coordinator doesn't steer attempts towards the worker that holds a warm one.
After a prune on the coordinator, the worker's attempts start with empty caches,
and the worker sets the earlier caches aside and deletes them.
An attempt whose request names no valid workspace, or asks for `--no-tool-caches`, gets empty caches.

Turning `--tool-caches` on trusts every client of the coordinator.
Each client names its own workspace and nothing authenticates the name,
so any client can write to any workspace's caches on the worker,
and what a step reads from a cache may reach a result that every workspace reuses.
Turn it on only where every client is trusted alike.

Nothing bounds how large the caches grow; size the volume that holds the container store for them.
Give each worker started with `--tool-caches` a container store of its own, as the Helm chart and the development
environment do: two workers on one store would share its caches, and each could set aside what the other uses.

Each attempt reports what its processes used, read from its cgroup as it ends: its CPU time, and its peak memory
where the memory controller is delegated to the worker's cgroup
and the kernel has `memory.peak`, as Linux 5.19 and later do.
The coordinator records both on the attempt's trace and in its metrics.
The peak memory is the cgroup's `memory.peak`, the most memory ever charged to the attempt's cgroup.
That counts what its processes allocated, the files they wrote to tmpfs such as `/dev/shm`,
the kernel's own memory for them, and the page cache charged to the cgroup,
mostly the pages of files the attempt wrote or first read.
The kernel reclaims the page cache of files on disk when memory is short,
so an attempt that installs packages or writes large files to disk can report several times the memory it needs.
Files on tmpfs hold memory, or swap, while they exist.
A worker whose cgroup holds processes, as a container's first process does in a cgroup namespace of its own,
moves them to a cgroup beneath it, `init`, so that it can pass the memory controller on to attempts' cgroups.
If it can't, the worker logs why when it starts and runs without counting peak memory.

## Compatibility

When a worker registers, as it does again after its coordinator restarts,
the coordinator checks that the worker's action version is its own, whichever release of Vamos the worker runs,
and refuses it otherwise, naming both action versions and both releases.
The action version changes when what a cache key covers or how a target is built changes,
so a worker that passes builds what the coordinator expects; a release that changes nothing of that keeps it.
During a rolling upgrade, workers of the earlier release therefore pass the check of an upgraded coordinator
and keep taking the work they can do if the action version is unchanged,
and are refused, until they are replaced, if it changed.
A worker that passes may still lack something a later release added.
A publication's uploads and taggings go only to a worker that says it makes them,
and wait while no such worker is registered.
Run the coordinator and its workers on the same release once the upgrade is done.

## Telemetry

A worker exports its own metrics over OpenTelemetry, as the standard `OTEL_*` environment variables configure it when
it starts; with none set, it exports nothing. It exports no traces: its coordinator exports its attempts' spans.

| Variable | Effect |
| --- | --- |
| `OTEL_METRICS_EXPORTER` | `otlp`, `console` or `none`; unset, `otlp` if an OTLP endpoint is set, and `none` otherwise. `prometheus` fails the start, since workers export over OTLP |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | The collector, which turns metric export on |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_HEADERS` | As for the coordinator |
| `OTEL_METRIC_EXPORT_INTERVAL`, `OTEL_METRIC_EXPORT_TIMEOUT` | How often, in milliseconds, metrics are exported, a minute by default, and how long an export may take |
| `OTEL_SDK_DISABLED` | `true` turns every export off |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | The resource the metrics are exported as; its instance is the host's name |

`OTEL_TRACES_EXPORTER`, set to an exporter other than `none`, is ignored, with a warning, unless
`OTEL_SDK_DISABLED=true` turns everything off. The worker counts `vamos.worker.fenced`, running attempts
it killed as their lease couldn't be renewed; `vamos.worker.events.dropped`, batches of an attempt's output and spans
the coordinator didn't take, but for those of an attempt it no longer counts; and `vamos.worker.cgroups.stuck`,
attempts' cgroups a kill couldn't empty in time, once each. Each is exported from zero.

Workers require root privileges, cgroup v2, a dedicated cgroup namespace, and chroot isolation.
See the [Remote execution reference](../remote.md#worker-requirements) for complete worker requirements.
