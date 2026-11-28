// Package load turns reachable Starlark targets into an execution graph.
//
// # Invariants
//
// Evaluation, configuration and source capture happen on the client.
// A package's BUILD file is named BUILD or BUILD.vms, never both; findBuildFile owns the names.
// Package loading is demand-driven, including labels discovered while configuring;
// there is no workspace-wide validation pass.
// A package's BUILD file runs whole, never while another is part way through: running it only declares its targets,
// whose rules are evaluated, resolving their references, as they are configured.
// BUILD mistakes retain source positions here rather than becoming executor graph-validation errors.
// The WORKSPACE file at the root of the workspace holding Request.Dir, and no other, is evaluated as the workspace
// opens, before any BUILD file loads, on a thread of its own whose only builtin is workspace(), which may name the
// workspace; Request.Opened is then given the name, "" for an unnamed workspace.
// The name never enters the graph or any key.
// The workspace root's vamos.lock is read once per load, and a malformed one, or one of a newer version, fails it;
// each pull's node takes the digest that the lockfile pins its normalized image and tag to, or none,
// and Request.Pin may pin the others, writing the lockfile, once the targets are configured and before any glob is
// read.
// A run() step's secrets are names alone; a step whose secret Request.Secrets lacks is refused once configured,
// before sources are captured.
//
// # Lifecycle
//
// Declaration, configuration, lowering and source capture are separate stages.
// Declaration runs each BUILD file whole, checking each rule call's shape and keeping its arguments, frozen;
// configuration makes each target's template from them, once or per configuration,
// which resolves the references they give, loading the packages those name,
// so that no package is ever loaded part way.
// Each honours the load's context: cancelWith stops a Starlark thread when it ends, and the load reports
// the interruption as the context's error, not the BUILD file's.
// Their state is private to one Load call.
// The returned graph and cached sources are the complete handoff; an executor must never need evaluation state.
//
// # Changes
//
// Start with Load and Request.
// In workspacefile.go, evalWorkspaceFile evaluates WORKSPACE, whose name graph.CheckWorkspaceName checks.
// LoadPublication loads a publication as the roots it checks and publishes, its checks then its images,
// and returns the Publication saying where each image goes; its repositories never enter the graph.
// expandPublication owns that expansion, which a build of a publication shares; resolve refuses a publication
// wherever a target names another, so that it is a root only.
// In buildfile.go, declaration and evalContext own deferred evaluation and builtin scope;
// loadError preserves nested failures.
// In config.go, confLabel, workspace.edge, workspace.template and configurer own target identity
// and dependency expansion; lowering constructs graph nodes,
// and workspace.targetIdentity gives each pull, layer and task its graph.Node.Target,
// which, unlike Desc, names the platform and every parameter's value even where the command's or a default gives them,
// so that target history keys a configuration alike in every invocation.
// workspace.readGlobs captures sources after configuration.
// Step values and their lowering live in step.go; changes must also reach graph and run.
// toolcache.go owns tool caches: tool_cache() declares one, which is no target, so workspace.target and resolve refuse
// its label wherever a target is wanted; mount() names one, and workspace.mounts resolves a task's or layer's
// tool_caches and refuses the conflicts that loading can see, checking each literal path with graph.CheckCachePath;
// checkNamedFor refuses a target that mounts caches in an unnamed workspace, as it is configured.
// A mount's environment is checked as a label, by parseEnvironment, as the template is made, but looked up only once
// configuration is done: configurer.bindEnvironments binds it to the nearest configuration of its label among the
// mounting target's bases, in one walk of the forest the bases make,
// and unboundEnvironment says why one names none, loading no package.
// vamos update configures without binding, so an environment never fails it or chooses a pull;
// a malformed one fails it only where checkRule checks a target strictly, and leaves it unsure elsewhere.
// Pulls, in pulls.go, returns the pulls that vamos update pins: those named, or every pull of the workspace, whose
// BUILD files it finds by walking it, the one workspace-wide scan, which skips hidden directories and other workspaces.
// lock.go owns the lockfile's format: ReadLock, Lock.Marshal, which gives the same bytes for the same pins,
// and UpdateLock, which holds the workspace's lock, an flock of its root on disk, while it reads the lockfile again and
// writes it durably through a temporary file renamed over it, so that concurrent writers each keep their pins;
// WouldUpdateLock says whether it would write, writing nothing.
// Fields that this Vamos doesn't know are kept on rewrite, a pin's while the pin is unchanged, so raise LockVersion
// only for a change that an older Vamos would get wrong even so.
package load
