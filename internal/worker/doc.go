// Package worker runs the attempts a coordinator assigns, each in a contained subprocess, and reports what they made.
//
// # Invariants
//
// Every process an attempt starts is in the attempt's cgroup, which the subprocess is started in, so that a kill
// reaches a command that daemonized itself; a worker that can't make cgroups refuses to register.
// An attempt never outlives its lease: the worker renews it by heartbeat and kills the attempt itself once the lease
// couldn't be renewed for most of its length, measured on this machine's monotonic clock from when the last
// renewed request was sent, since the coordinator renewed on receiving it, whatever request is still in flight,
// so that the coordinator may treat an expired lease as a stopped attempt; the kill is issued before the lease ends,
// and a process in uninterruptible sleep may take longer to be gone.
// The coordinator starts the first lease before sending the assignment, whose delivery may take any part of it,
// so the subprocess starts only once a renewal has been answered, and the fence counts from that renewal's send.
// A heartbeat that gets no answer, or times out, is a transport failure that only the fence decides; an answer that
// the attempt is stale, or asks for the kill, kills it at once.
// After a kill, after self-fencing, and on starting after a crash, the worker removes the attempt's container,
// which run names for the attempt, and its cgroup.
// The subprocess is told the worker's graph root and run root, so that it builds where the worker cleans up.
// On shutdown the worker waits for the attempts it has killed for one deadline in all, not one each.
// The worker's registry credentials are its own; nothing of the client's reaches it: it pushes, uploads and writes
// a publication's tags with them, since a coordinator contacts no destination registry itself.
// At registration the worker reports the platforms it emulates, read from the enabled qemu handlers in binfmt_misc,
// so that the coordinator sends it emulated work for them and no other.
// A worker started with Config.ToolCaches keeps the workspaces' tool caches under
// <cacheDir>/worker-tool-caches/<digest of its graph root>/<cache epoch>/, the epoch the coordinator names with each
// assignment and registration: its assignment loop chooses each attempt's root in memory, in the order the coordinator
// made the assignments, makes every valid epoch it is given current, and pins the epoch of an attempt given persistent
// caches until the attempt's cgroup subtree is gone; no epoch is moved or deleted while an attempt that mounts it
// runs. Its cleanup loop, the only one that touches the caches on disk, sets aside every other epoch, by renaming it
// beside the root and deleting it, reserving it meanwhile so that its assignments get empty caches, and sets nothing
// aside while cgroups an earlier run left still hold processes, or the worker's cgroups can't be listed; it records
// every attempt cgroup it makes before making it, so that no listing counts one of this run's as an earlier run's.
//
// # Lifecycle
//
// Run registers, then asks for assignments until the context ends; a coordinator that can't be reached for a lease,
// or that has restarted and knows nothing of the registration, makes the worker kill what it runs and register again.
// Each attempt is run.Attempt in a subprocess of this binary, given its assignment on standard input, which always
// carries a trace context, so that the attempt always records; its output and spans come back as lines,
// which the worker sends to the coordinator in batches the transport takes, reading no more while a bounded amount
// waits, so that a slow coordinator slows the attempt's output, and its last line is the report,
// which the worker sends once the subprocess has ended and its container is gone.
// Each span fits on a line, since the attempt's recorder bounds it; a line that can't be read all the same
// kills the subprocess, which would otherwise block writing the rest, and fails the attempt.
// A killed attempt reports nothing but what its process reported before the kill, with its output ended: the
// coordinator has stopped counting it, or tries it again once its lease has expired, which a report the kill made
// would prevent. A kill that finds nothing running, as one that comes while the last events are sent, leaves the
// process's own end to stand.
// The report carries what the attempt's processes used, read from its cgroup once the subprocess has exited and
// before the cgroup is removed: its CPU time, always, and its peak memory where the memory controller reaches the
// worker's cgroups, which the worker enables there if the cgroup above them was given it,
// and the kernel has memory.peak, as Linux 5.19 and later do; what the cgroup can't tell is left out.
// The peak is memory.peak's, which counts all the memory charged to the attempt's cgroup:
// what its processes allocated, their tmpfs files and kernel memory, and the page cache charged to it,
// so the peak can be far more than they need.
// A cgroup that holds processes can't pass controllers on, so a worker whose own cgroup is that one, as when it is a
// container's first process in a cgroup namespace of its own, as the Helm chart starts it, first moves its cgroup's
// processes, itself among them, to a leaf beneath it, init, as Docker-in-Docker does; it moves no other cgroup's.
// The worker exports its own counters, of attempts it fenced, batches of events the coordinator didn't take and
// cgroups a kill couldn't empty, over OTLP, as the standard OTEL_* variables say; it exports no spans, which its
// coordinator does.
//
// # Changes
//
// cgroup.go owns containment; worker.go registration and the work loop; attempt.go one attempt's subprocess,
// heartbeats, fencing and relay; toolcache.go the tool caches of a worker started with --tool-caches and their
// cleanup loop; emulation.go reads the binfmt_misc handlers; metrics.go the worker's counters.
// ChildFromEnv and TestChild let a test binary be the subprocess.
// worker_test.go runs a worker against an in-process coordinator and registry.
package worker
