# Contributor workflow

Work inside the [devcontainer](../../.devcontainer/devcontainer.json).
Image builds need root, a privileged container, `BUILDAH_ISOLATION=chroot`
and a volume for `/var/lib/containers`; no OCI runtime is installed.
The Docker socket is mounted for destination checks.
`run` steps for another architecture use the emulators the Docker host's kernel has registered,
with nothing to set up in the devcontainer, as [docs/developer/container-builds.md](../../docs/developer/container-builds.md#emulation-and-binfmt_misc)
explains.
Docker Desktop registers them itself;
a Linux host without them needs them registered on the host,
such as with `docker run --privileged --rm tonistiigi/binfmt --install all`,
which lasts until the host reboots.
See [testing.md](testing.md) for required validation.

When working in herdr, the devcontainer has the Claude, Codex and Antigravity integrations installed.
herdr skips first-run onboarding and starts panes in Bash.
Git operations over HTTPS to `github.com`, including `git push`, use GitHub CLI credentials.

Use gofmt and keep lines within 120 columns, counting a tab as four; `scripts/check` enforces both.
Format `BUILD`, `BUILD.vms`, `WORKSPACE` and `.star` files with buildifier, from the repository root:

```sh
git ls-files -z -- BUILD '*/BUILD' BUILD.vms '*/BUILD.vms' WORKSPACE '*/WORKSPACE' '*.star' | xargs -0 buildifier
```

The devcontainer's bazelbuild.vscode-bazel extension does the same as a file is saved,
and `scripts/check`, the check workflow and the root `BUILD`'s `buildifier` task fail on a file it would change.
buildifier finds [.buildifier.json](../../.buildifier.json) beside the `WORKSPACE` above the working directory,
so it must run from the root: in an example, the example's own `WORKSPACE` hides the root's configuration.
`buildifier -r` misses `BUILD.vms`, hence the list of files.
[.buildifier-tables.json](../../.buildifier-tables.json) replaces buildifier's Bazel tables.
Its `NamePriority` orders each rule's and step's arguments as the reference documents them,
`name` and `params` first and file selection last, and it sorts only `include` and `exclude`, whose order is moot.
Without a priority, a keyword sorts alphabetically, which is harmless for `env()` and `dep()`;
a new parameter needs a priority wherever that order would read badly.
The `unsorted-dict-items` warning stays off, since a publication's `images` publish in their dictionary's order.
For prose, use the semantic line breaks in [documentation.md](documentation.md), and its exceptions to wrapping.
Match the existing comment density: document functions and add short explanations for non-obvious choices.
Documentation placement is defined in [documentation.md](documentation.md);
package behavior lives in `doc.go` and individual symbol contracts.

Read BUILD files and project sources through `afero.Fs`.
Real filesystem access is for output artifacts, cached content and container storage.
Send target statuses and step output through `sched.Events`, which a job turns into `api.Event`s;
the CLI renders them through the invocation's writers, which Cobra configures.
Do not print executor output directly to `os.Stdout`.

Errors are part of the interface.
Test the message for every new user mistake.
Report BUILD errors as one line with `file:line:col` and the offending operation;
destination errors must name the destination.
See `describeEvalError`, `loadError` and `posError` in [load](../../internal/load/doc.go)
and destination wrapping in [cli.go](../../internal/cli/cli.go).
Cheap validation belongs before execution, without an extra project scan.
Keep filesystem selection checks on reachable globs' actual reads.
Command-line mistakes print usage; runtime failures do not.
`main` owns the final `vamos: <error>` prefix and Cobra error printing stays silenced.
Buildah's chroot helper can write failure noise directly to stderr; Vamos cannot suppress that output.

Before adding a dependency, inspect [go.mod](../../go.mod):
useful libraries may already be indirect buildah dependencies.
Pin new or upgraded modules to a release at least two weeks old unless an earlier fix is needed.
Run `go mod tidy` after changing imports.
Import constraints are in [TestImportRules](../../internal/deps_test.go), not inferred from directory placement.

Example-specific setup and checks remain in their project guides:
[TypeScript UI](../../examples/typescript-ui/README.md),
[TypeScript MCP](../../examples/typescript-mcp/README.md), [FastMCP](../../examples/fastmcp/README.md),
[Strawberry React](../../examples/strawberry-react/README.md) and [Go CLI](../../examples/golang-cli/README.md).
