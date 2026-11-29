// Package sched schedules a graph's actions: it walks the graph in dependency order, computes each action's key,
// looks its result up, and hands a Runner the actions that must run, sharing each in flight among the jobs that need
// it and recording what the runner reports.
//
// # Invariants
//
// The package imports neither buildah, the container store nor Starlark, so that a coordinator, which never
// executes an action itself, links none of them; TestImportRules holds it to that.
// A Scheduler never opens container storage: a Request carries everything an action needs, the tag record of a
// resolve included, and the Runner reads no record and no graph. Request and Report cross as JSON, from a coordinator
// to a worker and back.
// Only Sharing writes results and tag records, once the runner has published the artifact and returned its Report,
// so that no record names an artifact that isn't there; the latest write wins. The Scheduler adds to target history,
// which names no artifact.
// Action keys exclude provenance, emulation, the platform an action runs on, locations and target naming,
// and of a tool cache, what it holds, where the executor keeps it, the workspace's name and the environment it is kept
// apart for, which choose only which directory is mounted and travel in Request,
// the environments in Request.CacheEnvironments, encoded so that they reach a worker;
// where each cache is mounted, which it is, and its owner and group are in the key;
// ActionVersion changes when what a key covers, or how a target is built, changes.
// An action runs on its image's platform where the executor runs that natively, as Options.Native and
// Options.Offered say, and otherwise on the graph's execution platform, which Request.RunPlatform says; only commands
// for another platform than that one are emulated, and an action that runs none may run on any.
// A key names a run() step's secrets by ID and how they are given, never by value; Request.Secrets, the values an
// action's steps use, is never encoded, so it reaches only a Runner in the job's own process, never a worker.
// Demanded tells a coordinator whether any attached job still wants an attempt, so that one waiting for a worker is
// taken back once every job that needed it has expired.
// Emulation is permission, not identity: a Request says whether its commands run emulated and whether its job
// permits that; Sharing lets a job without the permission attach to an emulating attempt in flight, since the
// result would be a hit moments later, but starts none for it, returning ErrEmulationNeeded, which the Scheduler
// renders as the mismatch message naming both platforms and both ways out; Permitted tells a coordinator whether a
// permitting job still needs an attempt, before it starts or retries one.
//
// # Lifecycle
//
// Jobs holds an executor's jobs: each runs in a goroutine of its own, appends its events to a Job, which retains a
// bounded number of them for watchers, by count and by bytes of output, and ends with a terminal event that carries
// its api.Outcome. A build, which StartBuild adds, is held by its watchers: unwatched for the grace period, its
// demand is withdrawn, which Withdrawn(ctx) tells the walk, so that nothing more starts while what runs finishes and
// is recorded; a finished job is evicted after the window, or once released, and remembered as expired.
// Without a grace period, as locally, nothing expires.
// Jobs keeps nothing on disk; an executor that does, as a coordinator does, reserves each Job's place, with Reserve,
// records it, then starts it, so that it records no Job the table refuses; is given each terminal event, with its
// position, before watchers see it, Spec.Ending; restores the finished ones after a restart, with Restore; and is
// told of evictions, OnEvict. A Job resumed after a restart gives positions past those of its earlier runs,
// Spec.First and Spec.Resumed, so that a watch from one of those gets a gap that says the executor restarted.
// A pull that the lockfile pins, through graph.Pull.Digest, resolves that index or image for every platform, its
// Action Pinned, so that it shares no attempt with a tag's resolve, and reads and writes the pin's record, which
// Action.RecordName names by digest, never the tag's, so that a moved tag changes nothing and a cached pin asks no
// registry anything; Sharing names the record itself. Pulls that share a record resolve in turn. A pin its registry
// won't give fails as ErrPinUnavailable, which crosses from a worker as AttemptFailure.PinUnavailable, and each job
// advises updating its own pull, since jobs share the attempt.
// A Scheduler resolves pulls first, then dispatches ready targets up to Options.Bound at once, checking cached
// results through a Checker and running the rest through the Runner, which Sharing wraps: an ordinary job attaches to
// an attempt of the same key in flight, a forced one never does, and an attempt is cancelled once no job is attached.
// Nodes of one job with the same key, as an index's platforms configure a task on an EXEC_PLATFORM base, share one
// attempt unless forced: Sharing tells each, through Joiner, whose attempt it joined, and the later report that they
// share the earlier's, or another build's, rather than that they build.
// Jobs of one executor may disagree on whether an action is emulated, as when a worker of its platform registered
// between their starts: one that runs it natively never attaches to another's emulated attempt, but starts its own,
// so that it never waits on an emulator or on another job's permission.
// Once a target fails nothing more is dispatched, what runs finishes and is recorded, and the first failure is the
// job's, as a failure naming its node, which the client renders against its graph.
// Every job records its trace through ForJob and saves its manifest, a JobTrace with an entry per node that went
// through the cache, before it returns its outcome; Sharing records each attempt's spans apart and stores them as the
// attempt's trace before it publishes, so that a result names the trace of the run that made it, and tells every job
// that waits for the attempt of it through Traced, a job that leaves the attempt running of its ID alone.
// A SpanSink, which RunJob and WithSpanSink take, is told the same trimmed spans that are stored, under the context
// of the job that recorded them, or that started the attempt even if it left: an attempt's, with its cache write, once
// its result is recorded and before any job is told of its end, so that a joiner's link, made by the attempt's ID,
// finds it; and a job's as RunJob returns, ended as it was when its work returned, cancelled if its context had ended.
// Every job's copy of an attempt's cache write is marked tracing.Shared, as the attempt's export holds it.
// sched never imports OpenTelemetry.
// Each pull's, layer's and task's span says it is a target, through tracing.Role, with its kind, configured target,
// outcome (hit, miss, joined, failed, cancelled, as its job's context says, or retried, as when its input is made
// again), the attempt that served it, and why a cached result was lost, from a bounded set; its status text is its
// status argument.
// In a named workspace, each layer and task keeps a history, named by HistoryName from the workspace and its
// graph.Node.Target: a miss reads it once and attribute, a pure function, finds the cause, forced, lost, new,
// own-inputs, upstream or dependency, against the nearest of its entries of the current ActionVersion; the entry is
// added once the target succeeds. A hit reads only the history's head, and adds its entry if its fingerprint isn't
// the newest or the history wasn't used for a week, so that a prune, which removes histories unused for
// cache.HistoryRetention, keeps it. History is best-effort: a failure is a span's argument and fails no target.
//
// # Changes
//
// scheduler.go owns dispatch, keys, epochs, cached resolves, index assembly, tag pinning and the emulation check;
// share.go owns attempts and the record writes; jobs.go owns events, retention and the bound on open jobs;
// action.go owns the keyed payload; jobtrace.go owns ForJob, JobTrace, Traced, SpanSink and the manifest's save;
// history.go owns target history, its entries, attribute and the order of causes;
// events.go carries statuses, output and a client's spans to events; failure.go crosses a Runner's error as data,
// AttemptFailure, and back; destination.go parses push destinations for both executors.
// The run package implements Runner and Checker with buildah;
// scheduler_test.go drives the scheduler with a fake, one target at a time and several.
package sched
