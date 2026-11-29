---
title: "Container builds and delivery"
description: "Source snapshots, platform selection and emulation, and delivering images and task outputs to destinations."
---

This document describes how Vamos loads and snapshots sources, chooses execution platforms and emulation,
and delivers completed images and task outputs to their destinations in a standalone local build.
Remote delivery over a shared cache registry and worker platform pools are covered in
[Remote execution](remote-execution.md).

## Evaluation and source snapshots

Graph evaluation is lazy: packages and targets not transitively required by the command's target arguments are never
loaded.
The single workspace-wide scan is `vamos update`, which traverses all packages to refresh lockfile pins.

During load, Vamos captures every referenced source tree into the content store before execution begins.
An `add()` step never reads live workspace files from the host filesystem during execution.
If a file is edited while a build is in progress, the build continues using the snapshot captured at load time,
preserving the association between action keys and executed inputs.

For the four target kinds and the artifacts they produce, see [Architecture](architecture.md#target-kinds-and-outputs);
for execution ownership, see [run](../../internal/run/doc.go).

## Platforms and emulation

Vamos distinguishes between two platforms throughout configuration, execution, and delivery:

- The **execution platform** (`EXEC_PLATFORM`) identifies the environment executing build commands.
- The **target platform** describes the OS and architecture of the resulting container image.

### Selecting the execution platform

The execution platform is a single graph-wide configuration chosen before loading begins from the platforms advertised
in `api.Capabilities.Platforms`.
Because it controls how `EXEC_PLATFORM` rules configure, it directly determines action keys and cache identity.

```mermaid
flowchart TD
    start(["choose execution platform"]) --> flag{"--exec-platform?"}
    flag -- "given" --> offered1{"executor<br/>offers it?"}
    offered1 -- "yes" --> use1["use it"]
    offered1 -- "no" --> refuse1["refused, listing<br/>those offered"]
    flag -- "no" --> def{"executor default<br/>set and offered?"}
    def -- "yes" --> use2["use it"]
    def -- "no" --> host{"executor offers<br/>this machine's?"}
    host -- "yes" --> use3["use this machine's"]
    host -- "no" --> count{"how many<br/>offered?"}
    count -- "one" --> only["use it"]
    count -- "none" --> refuse2["refused: nothing<br/>to run commands on"]
    count -- "several" --> refuse3["refused: choose one<br/>with --exec-platform"]
```

In a local build, the executor offers the host's own platform, so the host platform is selected automatically.

### Where an action runs

After loading completes, `Scheduler.runPlatform` chooses where each individual action runs,
recording it in `sched.Request.RunPlatform` (outside the action key):

```mermaid
flowchart TD
    action(["action for an image of platform P"])
    action --> native{"Executor runs P natively?<br/>(Options.Native, Options.Offered)"}
    native -- "yes" --> onP["prefers P"]
    native -- "no" --> onExec["prefers the execution platform"]
    onP --> cmdsP{"Runs commands?"}
    onExec --> cmds{"Runs commands?"}
    cmdsP -- "no" --> any["runs on the preferred platform<br/>(or any available platform)"]
    cmds -- "no" --> any
    cmdsP -- "yes" --> runP["runs natively on P"]
    cmds -- "yes" --> emu["commands run emulated"]
    emu --> permit{"Emulation opt-in<br/>required?"}
    permit -- "no (local executor)" --> runemu["runs, provenance records emulation"]
    permit -- "yes, and --emulate given" --> runemu
    permit -- "yes, not given" --> refuse["target refused<br/>before running"]
```

The local executor does not require `--emulate` opt-in, executing foreign-architecture commands locally whenever a
kernel emulator handler is available.
For multi-platform worker pools and coordinator opt-in rules, see
[Remote execution](remote-execution.md#platforms-and-emulation).

### Multi-platform indexes and single-image destinations

How an `image_index` target evaluates depends on the command:

- `build`, `push`, and `publish` build and preserve the full multi-platform index.
- `load` and `save` select a single platform manifest before evaluating dependencies,
  avoiding building image variants that Docker daemons or single-image archives cannot consume.

Edge propagation and single-image root selection are managed by `workspace.edge` and `workspace.imageRoot`
in [load](../../internal/load/doc.go).

### Emulation and binfmt_misc

Cross-compilation and emulated binary execution are distinct mechanisms.
Where possible, prefer native cross-compilation toolchains
(as in [golang-cli/BUILD](../../examples/golang-cli/BUILD)).
When `run()` steps execute foreign binaries directly, execution relies on the Linux kernel's `binfmt_misc` facility.

`binfmt_misc` handlers belong to the host kernel rather than individual containers:

- Handlers registered with the `F` (fix-binary) flag—including those registered by Docker Desktop
  and `tonistiigi/binfmt`—open the emulator binary at registration time.
  They execute foreign binaries inside any container without mounting `/proc/sys/fs/binfmt_misc`
  and without copying the emulator binary into the container filesystem.
- Handlers registered without the `F` flag resolve the emulator path inside the container executing the binary,
  requiring the emulator to exist in the container's filesystem.

Mounting `/proc/sys/fs/binfmt_misc` inside a container exposes only administrative registration files;
it does not resolve `exec format error` failures.
For Docker Desktop's bundled QEMU setup, see Docker's
[multi-platform emulation guide](https://docs.docker.com/build/building/multi-platform/#qemu).
On Apple silicon macOS hosts, Rosetta provides hardware-assisted `x86_64` emulation through Docker Desktop's VM.

## Artifact delivery

Delivery in the finish phase is decoupled from target execution and caching.
When a build succeeds, its target results remain cached even if subsequent delivery fails;
Vamos never rolls back cache writes on a delivery error.

### Reading completed outputs

The finish phase reads artifacts solely from result stores;
it never inspects loader state, live workspace files, or the executor's internal working directories.

```mermaid
flowchart LR
    img(["image result"]) --> export["export job:<br/>publish blobs to content store"] --> layout["finish reads via<br/>OCI layout"] --> idest[/"Docker, archive,<br/>or client push"/]
    idx(["index result"]) --> members["assembled from<br/>members' blobs"] --> idest
    task(["task result"]) --> files["read tree from<br/>content store"] --> fdest[/"local directory"/]
```

- For `load` and `save`, the local executor runs an **export job** that writes the image's layers and manifest
  as blobs into the content store.
  Finish then reads them through an OCI layout and streams them directly to the local Docker daemon or an OCI archive.
- For `push` and `publish`, delivery normally runs as a job on the executor using the executor's registry credentials.
  Passing `--push-from=client` moves delivery into the finish phase instead, using the client's credentials and
  local registry settings (`--tls-verify`).
- For task outputs, finish reads the output file tree directly from the content store and installs it into the
  target directory.

In remote execution, workers push built layers to a shared cache registry and the coordinator does not run export
jobs; finish reads directly from that registry.
See [Remote execution](remote-execution.md#image-locations-and-delivery).

### Publications

Publication delivers one or more images across two phases so destination tags are never modified until every image's
content has been uploaded:

```mermaid
sequenceDiagram
    participant P as Publisher (executor job or finish.Publish)
    participant R as Destination registries

    rect rgba(127,127,127,0.1)
    Note over P,R: Phase 1: upload, changing no tag
    loop every image
        P->>R: transfer.Upload by digest
    end
    end
    alt any upload failed
        P-->>P: fail, no tag written
    else every upload succeeded
        rect rgba(127,127,127,0.1)
        Note over P,R: Phase 2: tag
        loop every tag, attempting each
            P->>R: transfer.Tag puts the uploaded manifest
            P->>R: read it back
        end
        end
        P-->>P: report which tags were written
    end
```

1. **Phase 1: Upload by digest.**
   Every blob and manifest is uploaded to destination registries by digest.
   Because no tag moves during this phase, a failed upload leaves existing tags untouched.
2. **Phase 2: Apply and verify tags.**
   Once every digest is uploaded, the publisher writes each tag and reads it back to verify.
   Transient network errors during registry HTTP calls are retried;
   if tagging fails partway through, the outcome reports which tags were successfully verified.

Both executor jobs and client-side finish reuse [transfer](../../internal/transfer/doc.go) for image copying.

### File destinations

Task outputs written to local directories use an atomic staging sequence:

```mermaid
stateDiagram-v2
    [*] --> Preflight: destination checks
    Preflight --> Prepare: write beside the destination
    Prepare --> Install: swap into place
    Install --> Cleanup: remove replaced files
    Cleanup --> [*]
    Preflight --> Failed
    Prepare --> Failed
    Install --> Failed
    Cleanup --> [*]: failure is only a warning
```

- **Preflight** checks destination permissions before extracting files.
- **Prepare** stages the extracted tree in a temporary sibling directory beside the destination.
- **Install** swaps the staged directory into place using atomic directory exchange (`exchange`).
  On filesystems that do not support atomic exchange (`EINVAL`), it falls back to a two-step rename that moves the
  existing directory aside first, leaving the destination path briefly absent.
- **Cleanup** deletes replaced files; cleanup errors emit warnings without failing the command.

### Host and container path mapping

Path translation rules across host filesystems and container chroots during source capture, checkout, and task output
extraction—including symlink handling, permission masking, and traversal bounds—are owned by the symbol comments of
`cache.Checkout`, `fileset.Walk`, `targetState.addSource`, and `collectOutput`.
