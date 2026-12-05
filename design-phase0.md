# Design draft: phase 0, remove compatibility paths

Status: draft. The outcome, requirements and decisions this design serves are in
[the roadmap](roadmap.md#phase-0-remove-compatibility-paths); this document holds how.

For this upgrade, clients, the coordinator and workers can be deployed together,
and a `vamos prune --all` is affordable.
So phase 0 removes the code that exists only so that different releases interoperate,
and the code that reads what an older release stored,
and replaces the scattered compatibility with explicit version ranges whose minimum and maximum are equal.
It is a one-time cleanup, not a policy:
a later change may widen a range again, and decides that for itself.

It comes first because phase 1 changes the stores, the worker protocol and their tests,
and would otherwise carry these paths through every one of them.

## What is removed, and what stays

Many of these paths serve an older release and an ordinary cause at once.
Phase 0 removes the older release's part, with its comments, tests and documentation,
and keeps the ordinary one.

| Area | Removed | Kept, for its ordinary causes |
| --- | --- | --- |
| Cache records ([records.go](internal/cache/records.go)) | Decoding a tag record's instance stored as a bare digest, and `TestTagRecordLegacyInstances`; resolving again an incomplete instance only an old record holds; results without `Provenance.Started` and `Took`, and `hitArgs`'s branch for them; results without a trace because Vamos kept none then; an empty `ToolCacheUse.Environment` from before environments; an earlier release's prune in `CacheEpoch`'s tests | A nil `Trace` when the attempt was left running or its trace couldn't be stored; an empty `Environment` for a cache given empty; making an epoch lazily for a new directory or a prune |
| Coordinator journal ([journal.go](internal/coord/journal.go)) | A record without `Native`, and its fallback to the configured platforms; repairing and journaling again an outer trace context on resume; a tombstone without a trace because manifests weren't kept by ID | Checking the outer trace context at `Submit`; a tombstone without a trace for a prune or a manifest that couldn't be stored |
| Worker protocol ([workers.go](internal/remote/workers.go), [pool.go](internal/coord/pool.go)) | `WorkerInfo.Publishes`, its gate and its wait message; `ModePush` as the zero value standing in for an older coordinator's push; a missing cache epoch from a coordinator before epochs, and `encodeAssignment`'s rationale of never refusing such a worker; `TestOlderWorkerDecodesNewFields`; event batches without `Clock`; a report without `Usage` from an older worker; `sched.Report.Ran`'s older-worker fallback; the feature test proxy that plays an older coordinator, and its scenario | A missing epoch that is unreadable, stale or dropped for size; no `Usage` when the cgroup tells nothing |
| Client API ([api.go](internal/api/api.go), [graph.go](internal/graph/graph.go)) | The unread `Trace` call context on push, publication, export and graph requests; a missing `Workspace` or `Node.Target` from an older client; a missing `ExecPlatform` from an older coordinator; a manifest stored before Vamos exported, and an outcome naming no manifest from an older executor | Unnamed workspaces and API clients; the default `NoToolCaches`; a coordinator configured with no execution platform; malformed trace contexts from other programs; manifests that couldn't be stored |
| Local tool caches ([toolcache.go](internal/run/toolcache.go)) | Directories from before environments, in comments, documentation and `TestPruneToolCaches` | |
| Lockfile ([lock.go](internal/load/lock.go)) | Keeping unknown fields on rewrite, which lets releases of one `LockVersion` share a lockfile | Refusing a lockfile of a newer `LockVersion` |
| Helm chart | Defaults for `--reuse-values` from a chart before persistence or telemetry; the note on clients before 0.1.4 in `NOTES.txt` and the `registries.conf` ConfigMap; smoke check P8, upgrading from the previous chart | |

Phase 0 also raises `sched.ActionVersion`,
so that a result an older release wrote is never reached, even in a cache nobody pruned.

## Supported version ranges

Today compatibility is implicit: fields an older peer omits and fallbacks for them,
each justified by a comment, with nothing saying which versions still need them or when they can go.
Phase 0 replaces that with a range the coordinator states for each kind of peer
and refuses anything outside:

| Peer | Version it states | Accepted |
| --- | --- | --- |
| Worker | A worker protocol version, new, raised by any change to the coordinator–worker messages | From a minimum to the coordinator's own; and `sched.ActionVersion` equal to the coordinator's, since it decides what keys mean |
| Client | A client API version, new, raised by any change to requests, capabilities, events or outcomes; and `graph.Version`, as today | From a minimum to the coordinator's own; and `api.Capabilities.GraphVersions`, as today |

These are protocol versions, small integers, not release names,
so development builds and releases compare the same way.

After phase 0 every range holds one version: its minimum and maximum are equal.
A peer outside it is refused with a message naming both versions,
so a worker or client left behind by a deployment fails loudly.
A worker states its version at registration.
A client states its version in a header on every request, which `remote.Server` checks,
and a request without one is refused:
a client from before phase 0, which would ignore a version in the capabilities, is refused all the same.

A later change that needs a mixed deployment widens a range:
it raises the current version and leaves the minimum where it is.
Each version has a named constant, such as `remote.WorkerV8`,
and each compatibility path branches on the constant of the version it serves, as `w.Version < remote.WorkerV8`.
Raising the minimum deletes the constants below it,
so every path that served them fails to compile, and the compiler, not a search, says which code to delete.
Had today's paths been written that way, phase 0 would have been a search for one constant.

## The upgrade

1. Drain the coordinator, so that no job is open, and remove its journal, since its records may lack what the
   new release no longer infers.
2. Deploy clients, the coordinator and workers together, with complete Helm values rather than `--reuse-values`.
3. Run `vamos prune` against the coordinator and in each local cache directory;
   until phase 1 it is still today's full wipe, which becomes `--all` there.
   That clears results and content, removes old tool-cache directories,
   and advances the cache epoch, which sets aside every worker's tool caches.
   A tag record in the old format survives the prune but no longer decodes,
   and an unreadable record already reads as none, so the tag is resolved again.

## Questions for the specification

- What a journal record's empty `Native` means once its older-record fallback is gone:
  the field is `omitempty`, so a current build recorded with no native platforms decodes as nil
  and today takes that fallback too.
