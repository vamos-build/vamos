# Architecture and phase boundaries

The design is explained, with diagrams, across three design documents:
[docs/developer/architecture.md](../../docs/developer/architecture.md)
for the load/run/finish phases, target kinds and client/executor boundary,
[docs/developer/execution-protocol.md](../../docs/developer/execution-protocol.md)
for the `api.Executor` contract and jobs,
and [docs/developer/package-layering.md](../../docs/developer/package-layering.md)
for package dependencies and new steps.
This file says what to check when changing them.

Keep the boundaries:

- No Starlark values, open project files or in-memory loader state may cross from load to run;
  the graph and the content store carry the build inputs. The workspace name, declared in `WORKSPACE`
  and evaluated before any `BUILD` file loads, travels separately as metadata on graph, push, publish and export
  requests; it is trusted as declared and enters neither the graph nor action keys.
- A value in [api](../../internal/api/doc.go) must survive JSON and name no host resource;
  `apitest.Contract` checks every `api.Executor`, and `apitest.JSON` proves values cross as JSON.
- Only [transfer](../../internal/transfer/doc.go) is shared by the client and executor sides.
- Dependency constraints are executable in [TestImportRules](../../internal/deps_test.go);
  consult that test before adding imports, rather than inferring rules from directory placement.
- Keep [main.go](../../main.go) limited to re-exec initialization, command execution and final error reporting;
  implementation belongs under `internal/`, and the independent example modules are BUILD clients.

Target identity before execution includes configuration.
See `confLabel` in [config.go](../../internal/load/config.go) for the loader's identity model
and [graph.doc.go](../../internal/graph/doc.go) for the serialized execution model.

For a new build step, change Starlark construction/lowering in [load/step.go](../../internal/load/step.go),
the encoded form and validation in [graph](../../internal/graph/doc.go),
the keyed form in [sched](../../internal/sched/doc.go), and execution in [run](../../internal/run/doc.go).
Raise `graph.Version` when graph meaning changes and `sched.ActionVersion` when what a key covers,
or how a target is built, changes; they are separate compatibility boundaries.

When a change alters a design decision, update the page in [docs/developer](../../docs/developer/README.md) that explains
it, its diagrams included, in the same change.
