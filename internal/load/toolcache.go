package load

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/vamos-build/vamos/internal/graph"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// toolCacheSpec is a tool cache, declared by a call to tool_cache(): a directory that the executor keeps between
// builds, or gives empty, and lends to the run() steps of the targets that mount it.
// It is no target: nothing builds it, and only mount() names it.
type toolCacheSpec struct {
	path         string // where a mount that doesn't override it puts it
	owner, group uint32 // of its directory; 0, root, if the rule gives neither
}

// makeToolCache makes the template of a tool_cache(): its path, and its owner and group.
// It is never given a function of ctx, so a mistake in its arguments fails as the BUILD file runs.
func (w *workspace) makeToolCache(
	_ *evalContext, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple,
) (string, any, error) {
	var name, p string
	var owner, group starlark.Value
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs,
		"name", &name,
		"path", &p,
		"owner?", &owner,
		"group?", &group,
	); err != nil {
		return "", nil, err
	}
	if err := graph.CheckCachePath("path", p); err != nil {
		return "", nil, fmt.Errorf("%s: %w", fn.Name(), err)
	}
	// The graph encodes its label as JSON, which would make two names that aren't UTF-8 one.
	if !utf8.ValidString(name) {
		return "", nil, fmt.Errorf("%s: name %q must be UTF-8, as the graph encodes it", fn.Name(), name)
	}
	s := &toolCacheSpec{path: p}
	// None is no owner or group, so that a function can pass on its own arguments' defaults.
	if owner == starlark.None {
		owner = nil
	}
	if group == starlark.None {
		group = nil
	}
	switch {
	case owner == nil && group == nil:
	case owner == nil || group == nil:
		return "", nil, fmt.Errorf("%s: owner and group are given together, or neither, "+
			"since either alone would leave the other to a default", fn.Name())
	default:
		var err error
		if s.owner, err = parseID(fn.Name(), "owner", owner); err != nil {
			return "", nil, err
		}
		if s.group, err = parseID(fn.Name(), "group", group); err != nil {
			return "", nil, err
		}
	}
	return name, s, nil
}

// parseID returns the numeric ID that v, the argument param of a call to fnName, gives as a string.
func parseID(fnName, param string, v starlark.Value) (uint32, error) {
	s, ok := starlark.AsString(v)
	if !ok {
		return 0, fmt.Errorf(`%s: %s is %s, want a numeric ID as a string, such as "1000"`, fnName, param, v.Type())
	}
	id, err := graph.ParseID(param, s)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", fnName, err)
	}
	return id, nil
}

// mountValue is the value of a call to mount(): a tool cache that a target mounts, named by its label,
// at the cache's own path or at path, if given, kept apart for the environment that environment names, if given.
type mountValue struct {
	ref    string // the label as given
	pkg    string // the package ref and env are relative to
	module bool   // made as a .star file was loaded, where labels are absolute, rather than for a BUILD file's package
	path   string // where to mount it instead of the cache's path, or ""
	env    string // the label of the target whose image the cache is kept apart for, as given, if hasEnv
	hasEnv bool
	pos    syntax.Position // of the call, where a malformed environment is reported
}

func (v *mountValue) Type() string          { return "mount" }
func (v *mountValue) Freeze()               {} // immutable
func (v *mountValue) Truth() starlark.Bool  { return true }
func (v *mountValue) Hash() (uint32, error) { return 0, errors.New("unhashable type: mount") }

func (v *mountValue) String() string {
	args := []string{starlark.String(v.ref).String()}
	if v.path != "" {
		args = append(args, "path = "+starlark.String(v.path).String())
	}
	if v.hasEnv {
		args = append(args, "environment = "+starlark.String(v.env).String())
	}
	return "mount(" + strings.Join(args, ", ") + ")"
}

// newMount implements mount(label, path, environment), which a task's or layer's tool_caches lists.
// Labels are relative to the package of the BUILD file running, as dep()'s are.
// The target that mounts it resolves the label and checks the path, so that their mistakes name the target, and checks
// the environment's syntax, reporting a mistake where mount() was called, since that is where it is fixed; a .star
// file's call, whose labels must be absolute, checks the environment's syntax as the call runs.
// The configured target binds the environment, once its bases are configured.
func (w *workspace) newMount(
	thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple,
) (starlark.Value, error) {
	var ref string
	var p, env starlark.Value
	err := starlark.UnpackArgs(fn.Name(), args, kwargs, "label", &ref, "path?", &p, "environment?", &env)
	if err != nil {
		return nil, err
	}
	c := contextOf(thread)
	if c.file == nil && !strings.HasPrefix(ref, "//") {
		return nil, fmt.Errorf(`%s: label %q: as a .star file is loaded, labels must start with "//"`, fn.Name(), ref)
	}
	v := &mountValue{ref: ref, module: c.file == nil, pos: callerPos(thread)}
	if c.file != nil {
		v.pkg = c.file.pkg
	}
	if _, _, err := parseLabel(ref, v.pkg); err != nil {
		return nil, fmt.Errorf("%s: %w", fn.Name(), err)
	}
	// None is no path, as for tool_cache()'s owner and group, so that a function can pass on its own default.
	if p != nil && p != starlark.None {
		s, ok := starlark.AsString(p)
		if !ok {
			return nil, fmt.Errorf("%s: path is %s, want string", fn.Name(), p.Type())
		}
		if s == "" {
			return nil, fmt.Errorf("%s: path must not be empty; leave it out to mount the cache at its own path",
				fn.Name())
		}
		v.path = s
	}
	// None is no environment, likewise, which is the mounting target's base.
	if env != nil && env != starlark.None {
		s, ok := starlark.AsString(env)
		if !ok {
			return nil, fmt.Errorf("%s: environment is %s, want a label", fn.Name(), env.Type())
		}
		v.env, v.hasEnv = s, true
		if v.module {
			if _, _, err := parseEnvironment(v.env, v.pkg, true); err != nil {
				return nil, fmt.Errorf("%s: environment %q: %w", fn.Name(), v.env, err)
			}
		}
	}
	return v, nil
}

// parseEnvironment returns the package and name of the target that ref, a mount's environment, names from package
// pkg, as parseLabel does, though more strictly, since the environment is looked up only once its target is
// configured: a name of pkg's is checked as any target's is, and a package must hold no NUL byte. For a mount made as
// a .star file is loaded, module, the label must be absolute. Bare "scratch", in a BUILD file, is returned as the name
// scratch in no package, which binding refuses as never an environment; in a label, as ":scratch", it is malformed,
// as no target can have the name.
func parseEnvironment(ref, pkg string, module bool) (string, string, error) {
	switch {
	case module && !strings.HasPrefix(ref, "//"):
		return "", "", errors.New(`as a .star file is loaded, labels must start with "//"`)
	case ref == scratch:
		return "", scratch, nil
	case strings.HasPrefix(ref, "//"):
		dir, name, err := parseLabel(ref, pkg)
		if err == nil && strings.Contains(dir, "\x00") {
			err = fmt.Errorf("label %q: %q must not contain a NUL byte", ref, dir)
		}
		return dir, name, err
	}
	name := strings.TrimPrefix(ref, ":")
	if err := checkName(name); err != nil {
		return "", "", fmt.Errorf("label %q: %w", ref, err)
	}
	return pkg, name, nil
}

// mountSpec is a tool cache that a target mounts, as its template has it, and the environment it is kept apart for.
type mountSpec struct {
	graph.ToolCache
	given *mountValue // the call to mount(), for messages
	// The package and name of the target whose image the cache is kept apart for, and its label, which binding looks
	// up among the bases; scratch alone for bare "scratch"; or none, for the mounting target's base.
	envPkg, envName, env string
}

// mounts returns the tool caches that list, the tool_caches argument of the call to fn declaring the target name,
// mounts, sorted by path, refusing what loading can see would make a mount conflict: a path a cache can't be mounted
// at, one path or one cache twice, nested paths, and s's steps and output, which must be filled in, putting a path
// into a cache, or giving a cache no run() step to be lent to.
func (w *workspace) mounts(
	c *evalContext, fn *starlark.Builtin, name string, list *starlark.List, s *targetSpec,
) ([]mountSpec, error) {
	who := fmt.Sprintf("%s %q", fn.Name(), name)
	mounts, err := w.resolveMounts(c, who, list)
	if err != nil || mounts == nil {
		return nil, err
	}
	if err := w.checkMountConflicts(who, mounts, s); err != nil {
		return nil, err
	}
	return mounts, nil
}

// resolveMounts returns the tool caches that list, the tool_caches argument of the target who, mounts, sorted by
// path, refusing a path a cache can't be mounted at, one path or one cache twice, nested paths, and an environment
// that is no label, which it reports where mount() was called.
// It runs as the target is made, so that list may name a cache declared anywhere. An environment's label is
// canonicalized, but not looked up, which binding does once the target's bases are configured, so that vamos update,
// which binds none, never fails or loads a package for a label that names no base.
func (w *workspace) resolveMounts(c *evalContext, who string, list *starlark.List) ([]mountSpec, error) {
	if list == nil || list.Len() == 0 {
		return nil, nil
	}
	// Every mount and its environment's syntax are checked before any cache is resolved,
	// since resolving one may load its package, which vamos update would then search for pulls,
	// though the list is refused.
	mounts := make([]mountSpec, list.Len())
	for i := range list.Len() {
		v, ok := list.Index(i).(*mountValue)
		if !ok {
			return nil, fmt.Errorf(`%s: tool_caches[%d] is %s, want mount(), such as mount("//tools:go-build")%s`,
				who, i, list.Index(i).Type(), functionHint(list.Index(i)))
		}
		m := mountSpec{given: v}
		if v.hasEnv {
			pkg, name, err := parseEnvironment(v.env, v.pkg, v.module)
			if err != nil {
				return nil, &posError{pos: v.pos, err: fmt.Errorf("mount: environment %q: %w", v.env, err)}
			}
			m.envPkg, m.envName, m.env = pkg, name, scratch
			if !(pkg == "" && name == scratch) {
				m.env = label(pkg, name)
			}
		}
		mounts[i] = m
	}
	for i := range mounts {
		m, v := &mounts[i], mounts[i].given
		param := fmt.Sprintf("tool_caches[%d]", i)
		ref := targetRef{ref: v.ref, pkg: v.pkg}
		d, err := w.resolveAs(c, who, param, &ref, useCache)
		if err != nil {
			return nil, err
		}
		// The graph encodes it as JSON, which would make two labels that aren't UTF-8 one.
		if !utf8.ValidString(ref.label) {
			return nil, fmt.Errorf("%s: %s: the tool cache %q must be named, in a package, by UTF-8, "+
				"as the graph encodes it", who, param, ref.label)
		}
		cache := d.static.(*toolCacheSpec)
		m.ToolCache = graph.ToolCache{Path: cache.path, Label: ref.label, Owner: cache.owner, Group: cache.group}
		if v.path != "" {
			if err := graph.CheckCachePath("path", v.path); err != nil {
				return nil, fmt.Errorf("%s: %s: %w", who, v, err)
			}
			m.Path = v.path
		}
		for _, other := range mounts[:i] {
			switch {
			case other.Label == m.Label:
				return nil, fmt.Errorf("%s mounts %s twice, at %s and %s; a target mounts each tool cache once",
					who, w.display(m.Label), other.Path, m.Path)
			case other.Path == m.Path:
				return nil, fmt.Errorf("%s mounts %s and %s both at %s; each tool cache needs a path of its own",
					who, w.display(other.Label), w.display(m.Label), m.Path)
			case graph.Within(m.Path, other.Path), graph.Within(other.Path, m.Path):
				outer, inner := other, *m
				if graph.Within(other.Path, m.Path) {
					outer, inner = *m, other
				}
				return nil, fmt.Errorf("%s mounts %s at %s, within %s at %s; tool caches can't be nested",
					who, w.display(inner.Label), inner.Path, w.display(outer.Label), outer.Path)
			}
		}
	}
	slices.SortFunc(mounts, func(a, b mountSpec) int { return cmp.Compare(a.Path, b.Path) })
	return mounts, nil
}

// bindEnvironments binds the environment of each mount of each configured target to the nearest configuration of its
// label among the target's bases, refusing one that names none.
// The bases make a forest, whose roots are pulls and targets on scratch.
// One depth-first walk visits it, in label order and then by configuration,
// so that the same mistake is reported first every time.
// As the walk enters a target, a stack for each label holds the target's bases, nearest last,
// so the target's mounts bind to the tops before the target itself is pushed for those built on it;
// it is popped as the walk leaves it.
// Binding configures nothing and loads no package:
// which configuration of a label a mount means is the one its chain already has.
func (cr *configurer) bindEnvironments() error {
	// Most builds name no environment, and need no walk.
	names := func(s *targetSpec) bool {
		return slices.ContainsFunc(s.mounts, func(m mountSpec) bool { return m.env != "" })
	}
	named := false
	for _, s := range cr.targets {
		if named = names(s); named {
			break
		}
	}
	if !named {
		return nil
	}
	var roots []confLabel
	children := map[confLabel][]confLabel{}
	for cl := range cr.pulls {
		roots = append(roots, cl)
	}
	for cl, s := range cr.targets {
		if s.base.label == scratch {
			roots = append(roots, cl)
		} else {
			children[s.base] = append(children[s.base], cl)
		}
	}
	identity := map[confLabel]string{}
	order := func(list []confLabel) {
		for _, cl := range list {
			if _, ok := identity[cl]; !ok {
				identity[cl] = cr.w.targetIdentity(cl)
			}
		}
		slices.SortFunc(list, func(a, b confLabel) int {
			return cmp.Or(cmp.Compare(a.label, b.label), cmp.Compare(identity[a], identity[b]))
		})
	}
	order(roots)
	stacks := map[string][]confLabel{}
	var visit func(cl confLabel) error
	visit = func(cl confLabel) error {
		if s, ok := cr.targets[cl]; ok && names(s) {
			s.envs = make([]confLabel, len(s.mounts))
			for i, m := range s.mounts {
				if m.env == "" {
					continue
				}
				stack := stacks[m.env]
				if len(stack) == 0 {
					return cr.w.unboundEnvironment(cl, m)
				}
				s.envs[i] = stack[len(stack)-1]
			}
		}
		stacks[cl.label] = append(stacks[cl.label], cl)
		order(children[cl])
		for _, child := range children[cl] {
			if err := visit(child); err != nil {
				return err
			}
		}
		stacks[cl.label] = stacks[cl.label][:len(stacks[cl.label])-1]
		return nil
	}
	for _, cl := range roots {
		if err := visit(cl); err != nil {
			return err
		}
	}
	return nil
}

// unboundEnvironment reports why m, a mount of the configured target cl, names no target among cl's bases: bare
// scratch is never one; in a package loaded, a tool cache is no target and a name it doesn't declare is reported as
// the loader reports one; a package with no BUILD file is none, and one that can't be told otherwise is reported with
// the loader's error, without loading it; and anything else, a target declared or a package whose BUILD file is found,
// is outside the bases.
func (w *workspace) unboundEnvironment(cl confLabel, m mountSpec) error {
	d := w.declaration(cl.label)
	at := fmt.Sprintf("%s: %s: %s", d.pos, w.describe(d.kind, confLabel{label: cl.label}), m.given)
	configuring := fmt.Sprintf(" (configuring %s)", w.describeConfigured(cl))
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%s: %s%s", at, fmt.Sprintf(format, args...), configuring)
	}
	if m.env == scratch {
		return refuse("%q is never an environment, which names a pull or layer in the target's base chain", scratch)
	}
	if f, ok := w.packages[m.envPkg]; ok {
		target, declared := f.decls[m.envName]
		switch {
		case !declared:
			return refuse("environment %q: %v", m.given.env, f.missing(m.envName, false))
		case target.kind == "tool_cache":
			return refuse("environment: %v", noTarget(m.given.env))
		}
	} else {
		err := w.checkPackageDir(m.envPkg)
		if err == nil {
			_, err = w.findBuildFile(filepath.Join(w.root, filepath.FromSlash(m.envPkg)))
		}
		if _, none := errors.AsType[*noBuildFileError](err); none {
			return refuse("environment %q names no package: %v", m.given.env, err)
		} else if err != nil {
			return refuse("environment %q: %v", m.given.env, err)
		}
	}
	return refuse("environment %q isn't among the target's bases; "+
		"a mount's environment is the target's base or one of its bases", m.given.env)
}

// literalPath returns p, a step's path, as it is once its "$$" escapes are expanded, and whether it refers to no
// variable, which only the image's environment settles.
func literalPath(p string) (string, bool) {
	variable := false
	expanded, err := graph.ExpandVars(p, func(string) string { variable = true; return "" })
	return expanded, err == nil && !variable
}

// checkMountConflicts refuses what s, the target who, does that loading can see would put a path in one of
// mounts: a literal add() destination or workdir() within one, once cleaned, a secret's file at, within or above one,
// or a task's source within one with no ".." component, which the executor resolves through symbolic links before
// applying it; and a target with no run() step to lend them to.
// A path with a variable, though not one with only "$$", which is a literal "$", or a source with "..", is left to the
// executor, which knows what they resolve to.
func (w *workspace) checkMountConflicts(who string, mounts []mountSpec, s *targetSpec) error {
	within := func(p string) (mountSpec, bool) {
		for _, m := range mounts {
			if graph.Within(p, m.Path) {
				return m, true
			}
		}
		return mountSpec{}, false
	}
	runs := false
	for _, in := range s.steps {
		switch in := in.(type) {
		case *addStep:
			dest, ok := literalPath(in.dest)
			if !ok {
				continue
			}
			if m, ok := within(path.Clean(dest)); ok {
				return fmt.Errorf("%s: %s puts files within the tool cache %s, mounted at %s; "+
					"what a step writes there stays in the cache", who, in, w.display(m.Label), m.Path)
			}
		case *workdirStep:
			dir, ok := literalPath(in.dir)
			if !ok {
				continue
			}
			if m, ok := within(path.Clean(dir)); ok {
				return fmt.Errorf("%s: %s is within the tool cache %s, mounted at %s; "+
					"the working directory can't be in a tool cache", who, in, w.display(m.Label), m.Path)
			}
		case *runStep:
			runs = true
			for _, secret := range in.secrets {
				if secret.File == "" {
					continue
				}
				for _, m := range mounts {
					if graph.Within(secret.File, m.Path) || graph.Within(m.Path, secret.File) {
						return fmt.Errorf("%s: %s gives secret %q as the file %s, which overlaps the tool cache %s, "+
							"mounted at %s", who, in, secret.ID, secret.File, w.display(m.Label), m.Path)
					}
				}
			}
		}
	}
	if s.task && s.source != "" && !slices.Contains(strings.Split(s.source, "/"), "..") {
		if m, ok := within(path.Clean(s.source)); ok {
			return fmt.Errorf("%s: source %q is within the tool cache %s, mounted at %s; "+
				"a task's output can't be in a tool cache", who, s.source, w.display(m.Label), m.Path)
		}
	}
	if !runs {
		return fmt.Errorf("%s mounts tool caches but has no run() step; tool caches are mounted only for run() steps",
			who)
	}
	return nil
}

// checkNamedFor refuses the target that d declares, configured as cl, if it mounts tool caches and the workspace has
// no name, which a cache is kept under. It is checked as the target is configured, so that an unused tool_cache rule,
// or a target nothing builds, costs nothing.
func (w *workspace) checkNamedFor(d *declaration, cl confLabel, s *targetSpec) error {
	if len(s.mounts) == 0 || w.name != "" {
		return nil
	}
	return fmt.Errorf("%s: %s mounts tool caches, so the workspace needs a name in WORKSPACE, "+
		`such as workspace(name = "com.example.app")`, d.pos, w.describe(d.kind, cl))
}

// noTarget reports that ref, a label given where a target is wanted, names a tool cache.
func noTarget(ref string) error {
	return fmt.Errorf("%q is a tool_cache(), which is no target: a tool cache is mounted with mount(), "+
		"in a task's or layer's tool_caches", ref)
}
