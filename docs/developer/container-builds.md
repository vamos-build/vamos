---
title: "Container builds and delivery"
description: "Platform selection and emulation, multi-platform indexes, and delivering images and task outputs to destinations."
---

This document describes how Vamos chooses execution platforms and emulation, handles multi-platform indexes,
and delivers completed images and task outputs to their destinations in a standalone local build.
Remote delivery over a shared cache registry and worker platform pools are covered
in [Remote execution](remote-execution.md).

## Platforms and emulation

Vamos distinguishes between two platforms throughout configuration, execution, and delivery:

- The **execution platform** (`EXEC_PLATFORM`) is the OS and architecture of the machine
  executing build commands natively.
- The **target platform** is the OS and architecture of the image or artifact being produced.

This separation supports three ways of building a target:

- **Native build**: a layer or task runs on the execution platform without emulation
  and produces an artifact for that same platform
  (for example, a C/C++ compiler running on `linux/amd64` to build a `linux/amd64` binary).
- **Emulated build**: a layer or task runs on the execution platform under emulation
  to produce an artifact for a different platform when its tools cannot cross-compile
  (for example, running `apt-get` inside a `linux/arm64` image on an `amd64` host).
- **Cross-compilation**:
  a task configured with `platform = EXEC_PLATFORM` runs natively on the execution platform without emulation
  and uses a cross-compiler (such as Go or C/C++, as in [golang-cli/BUILD](../../examples/golang-cli/BUILD))
  to produce outputs for a different target platform, which a target-platform layer then adds.

### Local execution and emulation

In a standalone local build, the executor offers only the host's own platform,
so `EXEC_PLATFORM` is always the host platform (unless `--exec-platform` asks for another platform, which is refused).
Because there is only one machine,
each action runs locally according to its target platform and whether it executes commands:

- **Host target platform**: runs natively.
- **Foreign target platform, no commands** (for example, an `add()`-only layer):
  assembles the image directly without emulation.
- **Foreign target platform, with commands**: runs under `binfmt_misc` emulation and records emulation in `Provenance`.
  The local executor does not require `--emulate` opt-in,
  running foreign commands whenever a kernel emulator handler is available.

In a local build, the executor offers the host's own platform, so the host platform is selected automatically.

### Multi-platform indexes and single-image destinations

How an `index` target evaluates depends on the command:

- `build`, `push`, and `publish` build and preserve the full multi-platform index.
- `load` and `save` select a single platform manifest before evaluating dependencies,
  avoiding building image variants that Docker daemons or single-image archives cannot consume.

Edge propagation and single-image root selection are managed by `workspace.edge` and `workspace.imageRoot`
in [load](../../internal/load/doc.go).

### Emulation and binfmt_misc

When `run()` steps execute foreign binaries directly (the emulated build case above) rather than cross-compiling,
execution relies on the Linux kernel's `binfmt_misc` facility.

`binfmt_misc` handlers belong to the host kernel rather than individual containers:

- Handlers registered with the `F` (fix-binary) flag—including those registered
  by Docker Desktop and `tonistiigi/binfmt`—open the emulator binary at registration time.
  They execute foreign binaries inside any container without mounting `/proc/sys/fs/binfmt_misc`
  and without copying the emulator binary into the container filesystem.
- Handlers registered without the `F` flag resolve the emulator path inside the container executing the binary,
  requiring the emulator to exist in the container's filesystem.

Mounting `/proc/sys/fs/binfmt_misc` inside a container exposes only administrative registration files;
it does not resolve `exec format error` failures.
For Docker Desktop's bundled QEMU setup,
see Docker's [multi-platform emulation guide](https://docs.docker.com/build/building/multi-platform/#qemu).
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

- For `load` and `save`,
  the local executor runs an **export job** that writes the image's layers and manifest as blobs into the content store.
  Finish reads them through an OCI layout
  and writes a Docker-format tarball (`docker-archive`, importable by `docker load`):
  `vamos save` stages the tarball beside the destination and renames it into place,
  while `vamos load` writes a temporary tarball first and sends it to the Docker daemon with the Docker client
  (so `$DOCKER_HOST`, `$DOCKER_CERT_PATH`, and `$DOCKER_TLS_VERIFY` work uniformly).
- For `push` and `publish`, delivery normally runs as a job on the executor using the executor's registry credentials.
  Passing `--push-from=client` moves delivery into the finish phase instead,
  using the client's credentials and local registry settings (`--tls-verify`).
- For task outputs, finish reads the output file tree directly from the content store
  and installs it into the target directory.

In remote execution, workers push built layers to a shared cache registry and the coordinator does not run export jobs;
finish reads directly from that registry.
See [Remote execution](remote-execution.md#image-locations-and-delivery).

### Publications

Publication delivers one or more images across two phases
so destination tags are never modified until every image's content has been uploaded:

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
  On filesystems that do not support atomic exchange (`EINVAL`),
  it falls back to a two-step rename that moves the existing directory aside first,
  leaving the destination path briefly absent.
- **Cleanup** deletes replaced files; cleanup errors emit warnings without failing the command.

### Host and container path mapping

Path translation rules across host filesystems and container chroots
during source capture, checkout, and task output extraction—including symlink handling, permission masking,
and traversal bounds—are owned by the symbol comments
of `cache.Checkout`, `fileset.Walk`, `targetState.addSource`, and `collectOutput`.
