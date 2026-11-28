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

Each attempt reports what its processes used, read from its cgroup as it ends: its CPU time, and its peak memory
where the memory controller is delegated to the worker's cgroup. The coordinator records both on the attempt's trace
and in its metrics.
The peak memory is the cgroup's `memory.peak`, which counts the page cache of the files the attempt read and wrote,
as well as the memory its processes allocated, so an attempt that installs packages or writes large files can report
several times the memory it needs: the kernel reclaims the cache when memory is short.
A worker whose cgroup holds processes, as a container's first process does in a cgroup namespace of its own,
moves them to a cgroup beneath it, `init`, so that it can pass the memory controller on to attempts' cgroups.
If it can't, the worker logs why when it starts and runs without counting peak memory.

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

A coordinator accepts a worker whose action version is its own, whichever release of Vamos the worker runs,
and refuses one whose action version differs when it registers, naming both versions.
The action version changes when what a cache key covers or how a target is built changes,
so a worker it accepts builds what the coordinator expects; a release that changes nothing of that keeps it.
During a rolling upgrade, workers of the earlier release therefore keep working for an upgraded coordinator
if the action version is unchanged, and are refused, until they are replaced, if it changed.
Run the coordinator and its workers on the same release once the upgrade is done.

Workers require root privileges, cgroup v2, a dedicated cgroup namespace, and chroot isolation.
See the [Remote execution reference](../remote.md#worker-requirements) for complete worker requirements.
