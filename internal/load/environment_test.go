package load

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vamos-build/vamos/internal/graph"
	"github.com/vamos-build/vamos/internal/testenv"

	imgspecv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/afero"
	"go.starlark.net/starlark"
)

// envRules starts a BUILD file of the tests of mounts' environments: a pull of busybox and the tool cache "tool".
const envRules = `pull(name = "busybox", image = "busybox", tag = "1.36")
tool_cache(name = "tool", path = "/cache")
`

// nodeByDesc returns the node of g that desc describes, failing the test if there is none.
func nodeByDesc(t *testing.T, g *graph.Graph, desc string) *graph.Node {
	t.Helper()
	for i := range g.Nodes {
		if g.Nodes[i].Desc == desc {
			return &g.Nodes[i]
		}
	}
	var descs []string
	for _, n := range g.Nodes {
		descs = append(descs, n.Desc)
	}
	t.Fatalf("the graph has no node %s; it has %s", desc, strings.Join(descs, ", "))
	return nil
}

// environments returns the environment of each mount of n, by the cache's label: the description of the node it
// names, or "" for none.
func environments(g *graph.Graph, n *graph.Node) map[string]string {
	envs := map[string]string{}
	for _, m := range n.Mounts() {
		envs[m.Label] = ""
		if m.Environment != nil {
			envs[m.Label] = g.Node(*m.Environment).Desc
		}
	}
	return envs
}

// TestMountEnvironmentBinds checks that a mount's environment binds to the nearest configuration of its label among
// the mounting target's bases, a pull included, however far down the chain, by a label relative to the BUILD file's
// package or absolute, and that None is no environment.
func TestMountEnvironmentBinds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		build   string
		others  map[string]string
		targets []string
		want    map[string]map[string]string // by node, the environment of each mount, by cache
	}{
		{
			name: "a base of a base",
			build: envRules + `
layer(name = "tools", base = "busybox")
layer(name = "source", base = "tools")
task(name = "app", base = "source", tool_caches = [mount("tool", environment = "tools")], steps = [run(["true"])])
`,
			targets: []string{"app"},
			want:    map[string]map[string]string{`task "app"`: {"//:tool": `layer "tools"`}},
		},
		{
			name: "a pull",
			build: envRules + `
layer(name = "deps", base = "busybox")
task(name = "app", base = "deps", tool_caches = [mount("tool", environment = "busybox")], steps = [run(["true"])])
`,
			targets: []string{"app"},
			want:    map[string]map[string]string{`task "app"`: {"//:tool": `pull "busybox"`}},
		},
		{
			name: "the base itself, by an absolute label",
			build: envRules + `
layer(name = "tools", base = "busybox")
task(name = "app", base = "tools", tool_caches = [mount("tool", environment = "//:tools")], steps = [run(["true"])])
`,
			targets: []string{"app"},
			want:    map[string]map[string]string{`task "app"`: {"//:tool": `layer "tools"`}},
		},
		{
			name: "None",
			build: envRules + `
task(name = "app", base = "busybox", tool_caches = [mount("tool", environment = None)], steps = [run(["true"])])
`,
			targets: []string{"app"},
			want:    map[string]map[string]string{`task "app"`: {"//:tool": ""}},
		},
		{
			name: "a base selected with a required parameter",
			build: envRules + `
layer(name = "tools", base = "busybox", params = {"flavor": param(type = "string")})
task(
    name = "app",
    base = dep("tools", flavor = "release"),
    tool_caches = [mount("tool", environment = "tools")],
    steps = [run(["true"])],
)
`,
			targets: []string{"app"},
			want:    map[string]map[string]string{`task "app"`: {"//:tool": `layer "tools" (flavor="release")`}},
		},
		{
			name: "a shared base, from two targets",
			build: envRules + `
layer(name = "tools", base = "busybox")
layer(name = "source", base = "tools")
task(name = "a", base = "source", tool_caches = [mount("tool", environment = "tools")], steps = [run(["true"])])
task(name = "b", base = "source", tool_caches = [mount("tool", environment = "tools")], steps = [run(["true"])])
`,
			targets: []string{"a", "b"},
			want: map[string]map[string]string{
				`task "a"`: {"//:tool": `layer "tools"`},
				`task "b"`: {"//:tool": `layer "tools"`},
			},
		},
		{
			// Declared in reverse path order, so that each environment must follow its own cache through sorting.
			name: "two mounts, each naming a base of its own",
			build: envRules + `
tool_cache(name = "a", path = "/a")
tool_cache(name = "z", path = "/z")
layer(name = "tools", base = "busybox")
layer(name = "source", base = "tools")
task(
    name = "app",
    base = "source",
    tool_caches = [mount("z", environment = "busybox"), mount("a", environment = "tools")],
    steps = [run(["true"])],
)
`,
			targets: []string{"app"},
			want:    map[string]map[string]string{`task "app"`: {"//:a": `layer "tools"`, "//:z": `pull "busybox"`}},
		},
		{
			name: "two mounts, one on the base",
			build: envRules + `
tool_cache(name = "other", path = "/other")
layer(name = "tools", base = "busybox")
layer(name = "source", base = "tools")
task(
    name = "app",
    base = "source",
    tool_caches = [mount("other", environment = "tools"), mount("tool")],
    steps = [run(["true"])],
)
`,
			targets: []string{"app"},
			want:    map[string]map[string]string{`task "app"`: {"//:tool": "", "//:other": `layer "tools"`}},
		},
		{
			name:  "a target of another package, given for a platform",
			build: envRules,
			others: map[string]string{"tools/BUILD": `
pull(name = "busybox", image = "busybox", tag = "1.36")
tool_cache(name = "tool", path = "/cache")
layer(name = "tools", base = "busybox")
`, "app/BUILD": `
layer(
    name = "app",
    base = dep("//tools:tools", platform = "linux/amd64"),
    tool_caches = [mount("//tools:tool", environment = "//tools:tools")],
    steps = [run(["true"])],
)
`},
			targets: []string{"//app:app"},
			want:    map[string]map[string]string{`layer "//app:app"`: {"//tools:tool": `layer "//tools:tools"`}},
		},
		{
			// t configures x as "inner" first, so configuring x as "outer", whose chain holds it, finds it configured
			// rather than reporting a cycle.
			name: "a layer naming its own label, configured inner first among its bases",
			build: envRules + `
layer(
    name = "x",
    params = {"v": "outer"},
    base = lambda ctx: "busybox" if ctx.v == "inner" else "y",
    tool_caches = lambda ctx: [mount("tool", environment = "x")] if ctx.v == "outer" else [],
    steps = [run(["true"])],
)
layer(name = "y", base = dep("x", v = "inner"))
task(name = "t", base = dep("x", v = "inner"), steps = [run(["true"])])
`,
			targets: []string{"t", "x"},
			want:    map[string]map[string]string{`layer "x"`: {"//:tool": `layer "x" (v="inner")`}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := loadNamed(t, tc.build, tc.others, tc.targets...)
			testenv.Must(t, err)
			// As an executor receives it.
			g, err = graph.Decode(graph.Encode(g))
			testenv.Must(t, err)
			for desc, want := range tc.want {
				if got := environments(g, nodeByDesc(t, g, desc)); !reflect.DeepEqual(got, want) {
					t.Errorf("%s's environments = %v; want %v", desc, got, want)
				}
			}
		})
	}
}

// TestMountEnvironmentAddsNoEdge checks that an environment adds no reference to the mounting node: its references
// are its base and what its steps add, as without one.
func TestMountEnvironmentAddsNoEdge(t *testing.T) {
	g, err := loadNamed(t, envRules+`
task(name = "gen", base = "busybox", steps = [run(["true"])], source = "/out", include = ["*"])
layer(name = "tools", base = "busybox")
layer(name = "source", base = "tools")
task(
    name = "app",
    base = "source",
    tool_caches = [mount("tool", environment = "tools")],
    steps = [add("gen", "/src"), run(["true"])],
)
`, nil, "app")
	testenv.Must(t, err)
	app := nodeByDesc(t, g, `task "app"`)
	want := []graph.Ref{app.Task.Base, *app.Task.Steps[0].From}
	if got := app.Refs(); !reflect.DeepEqual(got, want) {
		t.Errorf("app's references = %v; want %v, its base and source", got, want)
	}
}

// TestMountEnvironmentRefusals checks that a build refuses a mount whose environment names no pull or layer among the
// mounting target's bases, saying where the target is declared, in which configuration, and why.
func TestMountEnvironmentRefusals(t *testing.T) {
	const app = `task(name = "app", base = "tools", tool_caches = [mount("tool", environment = %q)], ` +
		`steps = [run(["true"])])`
	for _, tc := range []struct {
		name    string
		build   string
		others  map[string]string
		targets []string
		want    string // the whole error
	}{
		{
			name: "a layer that is no base",
			build: envRules + "layer(name = \"tools\", base = \"busybox\")\n" +
				"layer(name = \"other\", base = \"busybox\")\n" + fmt.Sprintf(app, "other"),
			want: `/project/BUILD:5:5: task "app": mount("tool", environment = "other"): environment "other" isn't ` +
				"among the target's bases; a mount's environment is the target's base or one of its bases " +
				"(configuring //:app)",
		},
		{
			name: "a task",
			build: envRules + `
task(name = "gen", base = "busybox", steps = [run(["true"])], source = "/out", include = ["*"])
layer(name = "tools", base = "busybox", steps = [add("gen", "/gen")])
` + fmt.Sprintf(app, "gen"),
			want: `/project/BUILD:6:5: task "app": mount("tool", environment = "gen"): environment "gen" isn't ` +
				"among the target's bases; a mount's environment is the target's base or one of its bases " +
				"(configuring //:app)",
		},
		{
			name:  "scratch",
			build: envRules + "layer(name = \"tools\", base = \"scratch\")\n" + fmt.Sprintf(app, "scratch"),
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "scratch"): "scratch" is never an ` +
				"environment, which names a pull or layer in the target's base chain (configuring //:app)",
		},
		{
			name: "scratch, for a target on scratch",
			build: envRules + `layer(name = "tools", base = "scratch", tool_caches = [mount("tool", ` +
				`environment = "scratch")], steps = [run(["true"])])`,
			targets: []string{"tools"},
			want: `/project/BUILD:3:6: layer "tools": mount("tool", environment = "scratch"): "scratch" is never ` +
				"an environment, which names a pull or layer in the target's base chain (configuring //:tools)",
		},
		{
			name:  "a tool cache",
			build: envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(app, "tool"),
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "tool"): environment: "tool" is a ` +
				"tool_cache(), which is no target: a tool cache is mounted with mount(), in a task's or layer's " +
				"tool_caches (configuring //:app)",
		},
		{
			name:  "a misspelled target",
			build: envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(app, "tols"),
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "tols"): environment "tols": ` +
				`/project/BUILD has no target "tols"; did you mean "tools"? (configuring //:app)`,
		},
		{
			name:  "a misspelled target in another loaded package",
			build: envRules + "layer(name = \"tools\", base = \"//check:tools\")\n" + fmt.Sprintf(app, "//check:tols"),
			others: map[string]string{"check/BUILD": `
pull(name = "busybox", image = "busybox", tag = "1.36")
layer(name = "tools", base = "busybox")
`},
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "//check:tols"): environment ` +
				`"//check:tols": /project/check/BUILD has no target "tols"; did you mean "tools"? (configuring //:app)`,
		},
		{
			name: "a misspelled target in a package declaring only the cache",
			build: `
pull(name = "busybox", image = "busybox", tag = "1.36")
layer(name = "tools", base = "busybox")
task(name = "app", base = "tools", tool_caches = [mount("//c:go-build", environment = "//c:go-buld")],
    steps = [run(["true"])])
`,
			others: map[string]string{"c/BUILD": `tool_cache(name = "go-build", path = "/cache")`},
			want: `/project/BUILD:4:5: task "app": mount("//c:go-build", environment = "//c:go-buld"): environment ` +
				`"//c:go-buld": /project/c/BUILD has no target "go-buld"; it declares none (configuring //:app)`,
		},
		{
			name: "its own label",
			build: envRules + `layer(name = "tools", base = "busybox", ` +
				`tool_caches = [mount("tool", environment = "tools")], steps = [run(["true"])])`,
			targets: []string{"tools"},
			want: `/project/BUILD:3:6: layer "tools": mount("tool", environment = "tools"): environment "tools" ` +
				"isn't among the target's bases; a mount's environment is the target's base or one of its bases " +
				"(configuring //:tools)",
		},
		{
			name: "a label configured only on a sibling branch",
			build: envRules + `
layer(name = "tools", base = "busybox")
layer(name = "x", base = "busybox")
task(name = "t", base = "x", steps = [run(["true"])])
` + fmt.Sprintf(app, "x"),
			targets: []string{"t", "app"},
			want: `/project/BUILD:7:5: task "app": mount("tool", environment = "x"): environment "x" isn't among ` +
				"the target's bases; a mount's environment is the target's base or one of its bases " +
				"(configuring //:app)",
		},
		{
			name:  "a misspelled package",
			build: envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(app, "//chek:check-tools"),
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "//chek:check-tools"): environment ` +
				`"//chek:check-tools" names no package: no BUILD or BUILD.vms file in /project/chek ` +
				"(configuring //:app)",
		},
		{
			name:   "a directory with no BUILD file",
			build:  envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(app, "//docs:tools"),
			others: map[string]string{"docs/README.md": "docs"},
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "//docs:tools"): environment ` +
				`"//docs:tools" names no package: no BUILD or BUILD.vms file in /project/docs (configuring //:app)`,
		},
		{
			name:   "a directory holding a directory named BUILD",
			build:  envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(app, "//y:tools"),
			others: map[string]string{"y/BUILD/README.md": "not a BUILD file"},
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "//y:tools"): environment ` +
				`"//y:tools" names no package: no BUILD or BUILD.vms file in /project/y (configuring //:app)`,
		},
		{
			name:   "a package nothing loads",
			build:  envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(app, "//x:tools"),
			others: map[string]string{"x/BUILD": "this isn't Starlark, which loading the package would report"},
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "//x:tools"): environment ` +
				`"//x:tools" isn't among the target's bases; a mount's environment is the target's base or one of ` +
				"its bases (configuring //:app)",
		},
		{
			name:   "a package with only BUILD.vms that nothing loads",
			build:  envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(app, "//x:tools"),
			others: map[string]string{"x/BUILD.vms": "layer(name = \"tools\", base = \"scratch\")"},
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "//x:tools"): environment ` +
				`"//x:tools" isn't among the target's bases; a mount's environment is the target's base or one of ` +
				"its bases (configuring //:app)",
		},
		{
			name:   "a package with both BUILD files",
			build:  envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(app, "//x:tools"),
			others: map[string]string{"x/BUILD": "", "x/BUILD.vms": ""},
			want: `/project/BUILD:4:5: task "app": mount("tool", environment = "//x:tools"): environment ` +
				`"//x:tools": /project/x has both BUILD and BUILD.vms; a package has one BUILD file, so remove one ` +
				"of them (configuring //:app)",
		},
		{
			name: "a static mount in a configuration other than the default",
			build: envRules + `
layer(name = "tools", base = "busybox")
layer(name = "other", base = "busybox")
layer(
    name = "app",
    base = "tools",
    params = {"mode": "debug"},
    tool_caches = [mount("tool", environment = "other")],
    steps = [run(["true"])],
)
task(name = "top", base = dep("app", mode = "release"), steps = [run(["true"])])
`,
			targets: []string{"top"},
			want: `/project/BUILD:6:6: layer "app": mount("tool", environment = "other"): environment "other" ` +
				"isn't among the target's bases; a mount's environment is the target's base or one of its bases " +
				`(configuring //:app with mode="release")`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets := tc.targets
			if targets == nil {
				targets = []string{"app"}
			}
			_, err := loadNamed(t, tc.build, tc.others, targets...)
			if err == nil || err.Error() != tc.want {
				t.Errorf("Load = %v;\nwant %s", err, tc.want)
			}
		})
	}
}

// TestMountEnvironmentRefusalIsStable checks that, with several mounts that bind to nothing, a build reports the same
// one every time, whatever order maps give the targets in.
func TestMountEnvironmentRefusalIsStable(t *testing.T) {
	build := envRules + `
layer(name = "tools", base = "busybox")
task(name = "a", base = "tools", tool_caches = [mount("tool", environment = "x")], steps = [run(["true"])])
task(name = "b", base = "tools", tool_caches = [mount("tool", environment = "y")], steps = [run(["true"])])
layer(name = "c", base = "busybox", tool_caches = [mount("tool", environment = "z")], steps = [run(["true"])])
`
	_, first := loadNamed(t, build, nil, "b", "c", "a")
	// Of the targets on busybox, c comes first in label order, and tools, on which a and b are built, after it.
	if first == nil || !strings.Contains(first.Error(), `layer "c"`) {
		t.Fatalf("Load = %v; want layer c's mount refused, first in label order", first)
	}
	for range 20 {
		if _, err := loadNamed(t, build, nil, "b", "c", "a"); err == nil || err.Error() != first.Error() {
			t.Fatalf("Load = %v; want %v again", err, first)
		}
	}
}

// TestMountEnvironmentMalformed checks that an environment that is no label, as the loader parses one, or that names
// scratch as a target, or holds a NUL byte, is refused where mount() is called, naming the argument.
func TestMountEnvironmentMalformed(t *testing.T) {
	for _, tc := range []struct {
		env  string // as Starlark source
		want string // what follows the position of the call
	}{
		{env: `""`, want: `mount: environment "": label "": name must not be empty`},
		{env: `":"`, want: `mount: environment ":": label ":": name must not be empty`},
		{env: `"tools:base"`, want: `mount: environment "tools:base": label "tools:base": name "tools:base" ` +
			`must not contain ":" or "/", which labels use`},
		{env: `":scratch"`, want: `mount: environment ":scratch": label ":scratch": name "scratch" is reserved ` +
			"for the empty base image"},
		{env: `"//pkg:scratch"`, want: `mount: environment "//pkg:scratch": label "//pkg:scratch": name "scratch" ` +
			"is reserved for the empty base image"},
		{env: `"//a\x00b:tools"`, want: `mount: environment "//a\x00b:tools": label "//a\x00b:tools": "a\x00b" ` +
			"must not contain a NUL byte"},
		{env: `"//tools"`, want: `mount: environment "//tools": label "//tools" must end with ":" and a target's name`},
		{env: `1`, want: "mount: environment is int, want a label"},
	} {
		t.Run(tc.env, func(t *testing.T) {
			build := envRules + `layer(name = "tools", base = "busybox")
task(name = "app", base = "tools", tool_caches = [mount("tool", environment = ` + tc.env + `)],
    steps = [run(["true"])])
`
			_, err := loadNamed(t, build, nil, "app")
			if err == nil || !strings.HasPrefix(err.Error(), "/project/BUILD:4:") ||
				!strings.HasSuffix(err.Error(), tc.want) {
				t.Errorf("Load = %v;\nwant one at the call to mount(), on line 4, ending %s", err, tc.want)
			}
		})
	}
}

// TestMountEnvironmentInStarFiles checks a mount made in a .star file: called by a function as a BUILD file runs, or
// as a target is configured, its labels resolve in the caller's package, and a malformed environment is reported at
// the call; made as the .star file is loaded, its labels must be absolute, and its environment is checked then.
func TestMountEnvironmentInStarFiles(t *testing.T) {
	const helpers = `
def m(env):
    return mount("tool", environment = env)
`
	pkg := `
load("//:helpers.star", "m")
pull(name = "busybox", image = "busybox", tag = "1.36")
tool_cache(name = "tool", path = "/cache")
layer(name = "tools", base = "busybox")
task(name = "now", base = "tools", tool_caches = [m("tools")], steps = [run(["true"])])
task(name = "later", base = "tools", tool_caches = lambda ctx: [m("tools")], steps = [run(["true"])])
`
	g, err := loadNamed(t, "", map[string]string{"helpers.star": helpers, "pkg/BUILD": pkg}, "//pkg:now", "//pkg:later")
	testenv.Must(t, err)
	for _, desc := range []string{`task "//pkg:now"`, `task "//pkg:later"`} {
		want := map[string]string{"//pkg:tool": `layer "//pkg:tools"`}
		if got := environments(g, nodeByDesc(t, g, desc)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s's environments = %v; want %v", desc, got, want)
		}
	}

	for _, tc := range []struct {
		name   string
		module string
		build  string
		want   string // the whole error, or "" if it loads
	}{
		{
			name:   "a malformed environment, called as a BUILD file runs",
			module: helpers,
			build:  `task(name = "app", base = "tools", tool_caches = [m(":")], steps = [run(["true"])])`,
			want:   `/project/helpers.star:3:17: mount: environment ":": label ":": name must not be empty`,
		},
		{
			name:   "a malformed environment, called by a function of ctx",
			module: helpers,
			build:  `task(name = "app", base = "tools", tool_caches = lambda ctx: [m(":")], steps = [run(["true"])])`,
			want: `/project/helpers.star:3:17: mount: environment ":": label ":": name must not be empty ` +
				"(configuring //:app)",
		},
		{
			name:   "bare scratch, as the module loads",
			module: `bad = mount("//:tool", environment = "scratch")`,
			build:  `task(name = "app", base = "tools", tool_caches = [bad], steps = [run(["true"])])`,
			want: `/project/helpers.star:1:12: mount: environment "scratch": as a .star file is loaded, labels ` +
				`must start with "//"`,
		},
		{
			name:   "a relative label, as the module loads",
			module: `bad = mount("//:tool", environment = "tools")`,
			build:  `task(name = "app", base = "tools", tool_caches = [bad], steps = [run(["true"])])`,
			want: `/project/helpers.star:1:12: mount: environment "tools": as a .star file is loaded, labels ` +
				`must start with "//"`,
		},
		{
			name:   "an absolute label, as the module loads",
			module: `bad = mount("//:tool", environment = "//:tools")`,
			build:  `task(name = "app", base = "tools", tool_caches = [bad], steps = [run(["true"])])`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := "\"m\""
			if !strings.Contains(tc.module, "def m") {
				names = "\"bad\""
			}
			build := "load(\"//:helpers.star\", " + names + ")\n" + envRules +
				"layer(name = \"tools\", base = \"busybox\")\n" + tc.build
			g, err := loadNamed(t, build, map[string]string{"helpers.star": tc.module}, "app")
			if tc.want == "" {
				testenv.Must(t, err)
				want := map[string]string{"//:tool": `layer "tools"`}
				if got := environments(g, nodeByDesc(t, g, `task "app"`)); !reflect.DeepEqual(got, want) {
					t.Errorf("app's environments = %v; want %v", got, want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load = %v;\nwant an error with %s", err, tc.want)
			}
		})
	}
}

// TestMountEnvironmentOnTwoPlatforms checks that a mount binds to the configuration of its environment that the
// mounting target's own chain has: a base configured for two platforms, and a target with a static template configured
// for two platforms, whose configurations share the template but bind to nodes of their own.
func TestMountEnvironmentOnTwoPlatforms(t *testing.T) {
	g, err := loadNamed(t, envRules+`
layer(name = "tools", base = "busybox")
task(
    name = "arm",
    base = dep("tools", platform = "linux/arm64"),
    tool_caches = [mount("tool", environment = "tools")],
    steps = [run(["true"])],
)
layer(name = "app", base = "tools", tool_caches = [mount("tool", environment = "tools")], steps = [run(["true"])])
index(name = "all", layer = "app", platforms = ["linux/amd64", "linux/arm64"])
`, nil, "arm", "all")
	testenv.Must(t, err)
	for desc, want := range map[string]string{
		`task "arm"`:                         `layer "tools" (platform=linux/arm64)`,
		`layer "app"`:                        `layer "tools"`,
		`layer "app" (platform=linux/arm64)`: `layer "tools" (platform=linux/arm64)`,
	} {
		got := environments(g, nodeByDesc(t, g, desc))
		if !reflect.DeepEqual(got, map[string]string{"//:tool": want}) {
			t.Errorf("%s's environments = %v; want //:tool's %s", desc, got, want)
		}
	}
}

// TestMountEnvironmentLinear checks that binding a long chain whose every layer names the chain's root as its
// environment takes time that grows with the chain, not its square.
func TestMountEnvironmentLinear(t *testing.T) {
	const n = 2000
	var b strings.Builder
	b.WriteString(envRules + "layer(name = \"l0\", base = \"busybox\")\n")
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "layer(name = \"l%d\", base = \"l%d\", tool_caches = [mount(\"tool\", environment = \"l0\")], "+
			"steps = [run([\"true\"])])\n", i, i-1)
	}
	start := time.Now()
	g, err := loadNamed(t, b.String(), nil, fmt.Sprintf("l%d", n))
	testenv.Must(t, err)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("loading took %v", took)
	}
	l0 := slices.IndexFunc(g.Nodes, func(n graph.Node) bool { return n.Desc == `layer "l0"` })
	bound := 0
	for _, node := range g.Nodes {
		if node.Layer == nil || node.Desc == `layer "l0"` {
			continue
		}
		if m := node.Mounts(); len(m) != 1 || m[0].Environment == nil || int(*m[0].Environment) != l0 {
			t.Fatalf("%s mounts %+v; want one cache bound to l0, node %d", node.Desc, m, l0)
		}
		bound++
	}
	if bound != n {
		t.Errorf("%d layers are bound; want %d", bound, n)
	}
}

// TestMountEnvironmentBindingIsLinear checks that binding a chain of configured targets far deeper than any BUILD file
// a test loads, each naming the chain's root, takes time that grows with the chain, not its square.
func TestMountEnvironmentBindingIsLinear(t *testing.T) {
	const n = 75_000
	w := &workspace{
		packages: map[string]*buildFile{},
		configs:  map[string]*config{},
		platform: &platformValue{imgspecv1.Platform{OS: "linux", Architecture: "amd64"}},
	}
	f := &buildFile{decls: map[string]*declaration{}}
	w.packages[""] = f
	cfg := w.intern(w.platform, nil, nil)
	mounting := []mountSpec{{Path: "/cache", Label: "//:tool", envName: "l0", env: "//:l0"}}
	cr := &configurer{w: w, pulls: map[confLabel]*pullSpec{}, targets: map[confLabel]*targetSpec{}}
	base := confLabel{label: scratch}
	for i := range n + 1 {
		name := fmt.Sprintf("l%d", i)
		f.decls[name] = &declaration{kind: "layer", file: f}
		cl := confLabel{"//:" + name, cfg}
		s := &targetSpec{id: cl, base: base}
		if i > 0 {
			s.mounts = mounting
		}
		cr.targets[cl], base = s, cl
	}
	start := time.Now()
	testenv.Must(t, cr.bindEnvironments())
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("binding took %v", took)
	}
	root := confLabel{"//:l0", cfg}
	for cl, s := range cr.targets {
		if cl != root && s.envs[0] != root {
			t.Fatalf("%s binds to %v; want l0", cl.label, s.envs[0])
		}
	}
}

// TestMountEnvironmentInAColonPackage checks that a relative environment in a package whose directory's name holds a
// colon binds, and that a misspelled one is refused as any other.
func TestMountEnvironmentInAColonPackage(t *testing.T) {
	for _, tc := range []struct {
		env, want string // want: the whole error, or "" if it binds
	}{
		{env: "tools"},
		{env: "tols", want: `/project/v2:tools/BUILD:5:5: task "app": mount("tool", environment = "tols"): ` +
			`environment "tols": /project/v2:tools/BUILD has no target "tols"; did you mean "tools"? ` +
			"(configuring //v2:tools:app)"},
	} {
		t.Run(tc.env, func(t *testing.T) {
			fsys := testenv.Project(t, map[string]string{
				"WORKSPACE": `workspace(name = "com.acme.shop")`,
				"v2:tools/BUILD": envRules + `layer(name = "tools", base = "busybox")
` + "\n" + fmt.Sprintf(`task(name = "app", base = "tools", tool_caches = [mount("tool", environment = %q)], `+
					`steps = [run(["true"])])`, tc.env),
			})
			g, err := Load(t.Context(), fsys, Request{
				Dir:          "/project/v2:tools",
				Targets:      []string{"app"},
				Want:         WantBuild,
				ExecPlatform: imgspecv1.Platform{OS: "linux", Architecture: "amd64"},
			})
			if tc.want != "" {
				if err == nil || err.Error() != tc.want {
					t.Errorf("Load = %v;\nwant %s", err, tc.want)
				}
				return
			}
			testenv.Must(t, err)
			want := map[string]string{"//v2:tools:tool": `layer "tools"`}
			if got := environments(g, nodeByDesc(t, g, `task "app"`)); !reflect.DeepEqual(got, want) {
				t.Errorf("app's environments = %v; want %v", got, want)
			}
		})
	}
}

// TestMountEnvironmentLookupFailures checks that a label whose package the loader can't look up, through a file or a
// symbolic link, is refused with the loader's own error for it, as a base naming it would be.
func TestMountEnvironmentLookupFailures(t *testing.T) {
	for _, tc := range []struct {
		name, pkg string
		links     map[string]string
	}{
		{name: "through a file", pkg: "README.md"},
		{name: "a symbolic link", pkg: "linked", links: map[string]string{"linked": "real"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			label := "//" + tc.pkg + ":tools"
			files := map[string]string{
				"WORKSPACE": `workspace(name = "com.acme.shop")`,
				"README.md": "a file",
				"real/BUILD": `pull(name = "busybox", image = "busybox", tag = "1.36")
layer(name = "tools", base = "busybox")`,
				"BUILD": envRules + "layer(name = \"tools\", base = \"busybox\")\n" + fmt.Sprintf(
					`task(name = "app", base = "tools", tool_caches = [mount("tool", environment = %q)], `+
						`steps = [run(["true"])])`, label) + "\n" +
					`layer(name = "based", base = "` + label + `")`,
			}
			fsys, _ := testenv.DiskProject(t, files, tc.links)
			load := func(target string) error {
				_, err := Load(t.Context(), fsys, Request{
					Dir:          "/project",
					Targets:      []string{target},
					Want:         WantBuild,
					ExecPlatform: imgspecv1.Platform{OS: "linux", Architecture: "amd64"},
				})
				return err
			}
			base := load("based")
			if base == nil {
				t.Fatalf("a base of %s loads", label)
			}
			// The loader's error for the package, after what the base's error says of the reference.
			_, loaderErr, _ := strings.Cut(base.Error(), fmt.Sprintf("base %q: ", label))
			want := fmt.Sprintf(`/project/BUILD:4:5: task "app": mount("tool", environment = %q): environment %q: %s `+
				"(configuring //:app)", label, label, loaderErr)
			if err := load("app"); err == nil || err.Error() != want {
				t.Errorf("Load = %v;\nwant %s", err, want)
			}
		})
	}
}

// TestMountEnvironmentNearest checks binding on configured graphs that the loader's cycle check lets through, where a
// chain holds one label twice: a mount binds to the nearest configuration of its label above the mounting target,
// a layer naming its own label binds to the inner configuration, and a configuration that shadows another is undone
// before the walk visits a sibling.
func TestMountEnvironmentNearest(t *testing.T) {
	// x configured as "inner" on scratch; y on it; x as "outer" on y, which names x; app on x outer, which names x;
	// and z, on x inner too, after x outer in label order, which names x.
	w := &workspace{
		packages: map[string]*buildFile{},
		configs:  map[string]*config{},
		platform: &platformValue{imgspecv1.Platform{OS: "linux", Architecture: "amd64"}},
	}
	f := &buildFile{pkg: "", path: "/project/BUILD", decls: map[string]*declaration{}}
	w.packages[""] = f
	v := []*param{{name: "v", kind: stringParam}}
	for _, name := range []string{"x", "y", "app", "z"} {
		d := &declaration{kind: "layer", file: f}
		if name == "x" {
			d.params = v
		}
		f.names, f.decls[name] = append(f.names, name), d
	}
	cl := func(name string, value string) confLabel {
		var values []starlark.Value
		if value != "" {
			values = []starlark.Value{starlark.String(value)}
		}
		params := w.declaration("//:" + name).params
		return confLabel{"//:" + name, w.intern(w.platform, params, values)}
	}
	mounting := []mountSpec{{Path: "/cache", Label: "//:tool", envName: "x", env: "//:x"}}
	inner, outer := cl("x", "inner"), cl("x", "outer")
	cr := &configurer{w: w, pulls: map[confLabel]*pullSpec{}, targets: map[confLabel]*targetSpec{
		inner:         {id: inner, base: confLabel{label: scratch}},
		cl("y", ""):   {id: cl("y", ""), base: inner},
		outer:         {id: outer, base: cl("y", ""), mounts: mounting},
		cl("app", ""): {id: cl("app", ""), base: outer, mounts: mounting},
		cl("z", ""):   {id: cl("z", ""), base: inner, mounts: mounting},
	}}
	testenv.Must(t, cr.bindEnvironments())
	for target, want := range map[confLabel]confLabel{outer: inner, cl("app", ""): outer, cl("z", ""): inner} {
		if got := cr.targets[target].envs[0]; got != want {
			t.Errorf("%s binds to %s; want %s", w.targetIdentity(target), w.targetIdentity(got),
				w.targetIdentity(want))
		}
	}
}

// TestPullsPassOverEnvironments checks that vamos update binds no environment: one that names no target, a tool
// cache, a target outside the bases or bare scratch, whether given as it is or by a function of ctx, neither fails
// it nor makes it unsure, nor loads a package that only an environment names.
func TestPullsPassOverEnvironments(t *testing.T) {
	for _, env := range []string{"tols", "tool", "other", "scratch", "//.elsewhere:tools"} {
		for _, computed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s computed=%v", env, computed), func(t *testing.T) {
				caches := fmt.Sprintf(`[mount("tool", environment = %q)]`, env)
				if computed {
					caches = "lambda ctx: " + caches
				}
				fsys := testenv.Project(t, map[string]string{
					"WORKSPACE": `workspace(name = "com.acme.shop")`,
					"BUILD": envRules + `
layer(name = "tools", base = "busybox")
layer(name = "other", base = "busybox")
task(name = "app", base = "tools", tool_caches = ` + caches + `, steps = [run(["true"])])
`,
					// A package that only the environment names, which no walk finds, since it is hidden.
					".elsewhere/BUILD": `pull(name = "never", image = "alpine", tag = "3")
layer(name = "tools", base = "never")`,
				})
				pulls, _, unsure, err := Pulls(t.Context(), fsys, Request{
					Dir:          "/project",
					ExecPlatform: imgspecv1.Platform{OS: "linux", Architecture: "amd64"},
				})
				testenv.Must(t, err)
				if unsure != "" || len(pulls) != 1 || pulls[0].Label != "busybox" {
					t.Errorf("Pulls = %+v, unsure %q; want busybox alone, and sure", pulls, unsure)
				}
			})
		}
	}
}

// TestPullsOnAMalformedEnvironment checks that vamos update fails on a malformed environment where it checks a
// target's rule strictly, as building it would: in a literal list of a target its walk finds, or that a static
// edge reaches; and is unsure of the pulls elsewhere: a list a function of ctx gives, a target reached only through a
// computed edge, a sibling of a target a static edge reaches, and a target of a package loaded with none reaching it.
func TestPullsOnAMalformedEnvironment(t *testing.T) {
	const hidden = `
pull(name = "busybox", image = "busybox", tag = "1.36")
tool_cache(name = "tool", path = "/cache")
layer(name = "tools", base = "busybox")
layer(name = "bad", base = "busybox", tool_caches = [mount("tool", environment = %s)], steps = [run(["true"])])
`
	for _, tc := range []struct {
		name   string
		build  string // the root package's, after envRules
		hidden string // .hidden/BUILD, if any, which the walk doesn't find
		env    string // as Starlark source, for %s in the BUILD files
		err    string // what the error ends with, or "" for an unsure update
		unsure string // the target that unsure names, for an unsure update: the one that couldn't be configured
	}{
		{
			name: "a literal list",
			build: `layer(name = "bad", base = "busybox", tool_caches = [mount("tool", environment = %s)], ` +
				`steps = [run(["true"])])`,
			env: `":"`,
			err: `mount: environment ":": label ":": name must not be empty`,
		},
		{
			name: "a literal list naming nothing",
			build: `layer(name = "bad", base = "busybox", tool_caches = [mount("tool", environment = %s)], ` +
				`steps = [run(["true"])])`,
			env: `""`,
			err: `mount: environment "": label "": name must not be empty`,
		},
		{
			name: "a literal list naming a target by a colon",
			build: `layer(name = "bad", base = "busybox", tool_caches = [mount("tool", environment = %s)], ` +
				`steps = [run(["true"])])`,
			env: `"tools:base"`,
			err: `name "tools:base" must not contain ":" or "/", which labels use`,
		},
		{
			name: "a literal list holding a NUL byte",
			build: `layer(name = "bad", base = "busybox", tool_caches = [mount("tool", environment = %s)], ` +
				`steps = [run(["true"])])`,
			env: `"//a\x00b:x"`,
			err: `must not contain a NUL byte`,
		},
		{
			name:   "a literal list a static edge reaches",
			build:  `task(name = "app", base = "//.hidden:bad", steps = [run(["true"])])`,
			hidden: hidden,
			env:    `":"`,
			err:    `mount: environment ":": label ":": name must not be empty`,
		},
		{
			name: "a literal list beside a base a function of ctx gives",
			build: `layer(name = "bad", base = lambda ctx: "busybox", ` +
				`tool_caches = [mount("tool", environment = %s)], steps = [run(["true"])])`,
			env: `":"`,
			err: `mount: environment ":": label ":": name must not be empty`,
		},
		{
			name: "a list a function of ctx gives",
			build: `layer(name = "bad", base = "busybox", ` +
				`tool_caches = lambda ctx: [mount("tool", environment = %s)], ` +
				`steps = [run(["true"])])`,
			env:    `":"`,
			unsure: `"bad"`,
		},
		{
			name: "a list a function of ctx gives, holding a NUL byte",
			build: `layer(name = "bad", base = "busybox", ` +
				`tool_caches = lambda ctx: [mount("tool", environment = %s)], ` +
				`steps = [run(["true"])])`,
			env:    `"//a\x00b:x"`,
			unsure: `"bad"`,
		},
		{
			name:   "a target reached only through a computed edge",
			build:  `task(name = "app", base = lambda ctx: "//.hidden:bad", steps = [run(["true"])])`,
			hidden: hidden,
			env:    `":"`,
			unsure: `"app"`,
		},
		{
			name:   "a sibling of a target a static edge reaches",
			build:  `task(name = "app", base = "//.hidden:tools", steps = [run(["true"])])`,
			hidden: hidden,
			env:    `":"`,
			unsure: `"bad"`,
		},
		{
			name:   "a sibling of a target a computed edge reaches",
			build:  `task(name = "app", base = lambda ctx: "//.hidden:tools", steps = [run(["true"])])`,
			hidden: hidden,
			env:    `":"`,
			unsure: `"bad"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"WORKSPACE": `workspace(name = "com.acme.shop")`,
				"BUILD":     envRules + strings.ReplaceAll(tc.build, "%s", tc.env),
			}
			if tc.hidden != "" {
				files[".hidden/BUILD"] = strings.ReplaceAll(tc.hidden, "%s", tc.env)
			}
			pulls, _, unsure, err := Pulls(t.Context(), testenv.Project(t, files), Request{
				Dir:          "/project",
				ExecPlatform: imgspecv1.Platform{OS: "linux", Architecture: "amd64"},
			})
			if tc.err != "" {
				if err == nil || !strings.HasSuffix(err.Error(), tc.err) {
					t.Errorf("Pulls = %v; want an error ending %s", err, tc.err)
				}
				return
			}
			testenv.Must(t, err)
			if !strings.HasPrefix(unsure, tc.unsure+", which couldn't be configured") &&
				!strings.HasPrefix(unsure, `"//.hidden:`+strings.Trim(tc.unsure, `"`)+`", which couldn't`) {
				t.Errorf("Pulls = %+v, unsure %q; want it unsure for the target %s", pulls, unsure, tc.unsure)
			}
		})
	}
}

// TestPullsSkipTheCachesOfAMalformedMountList checks that a malformed environment in a list that a function of ctx
// gives is refused before any of the list's caches is resolved,
// so that vamos update loads no package for them and pins none of their pulls, though it is unsure of app.
func TestPullsSkipTheCachesOfAMalformedMountList(t *testing.T) {
	for _, mounts := range []string{
		`mount("//.hidden:tool", environment = ":")`,
		`mount("//.hidden:tool"), mount("other", environment = ":")`,
	} {
		t.Run(mounts, func(t *testing.T) {
			pulls, _, unsure, err := Pulls(t.Context(), testenv.Project(t, map[string]string{
				"WORKSPACE": `workspace(name = "com.acme.shop")`,
				".hidden/BUILD": `pull(name = "hidden", image = "alpine", tag = "3")
tool_cache(name = "tool", path = "/cache")`,
				"BUILD": envRules + `tool_cache(name = "other", path = "/other")
task(name = "app", base = "busybox", tool_caches = lambda ctx: [` + mounts + `], steps = [run(["true"])])`,
			}), Request{Dir: "/project", ExecPlatform: imgspecv1.Platform{OS: "linux", Architecture: "amd64"}})
			testenv.Must(t, err)
			if !strings.HasPrefix(unsure, `"app", which couldn't be configured`) || len(pulls) != 1 ||
				pulls[0].Label != "busybox" {
				t.Errorf("Pulls = %+v, unsure %q; want busybox alone, and unsure of app", pulls, unsure)
			}
		})
	}
}

// TestPullsLoadAModuleWithAMalformedEnvironment checks that vamos update fails when a module whose top-level mount()
// is malformed is loaded by a BUILD file its walk finds.
func TestPullsLoadAModuleWithAMalformedEnvironment(t *testing.T) {
	_, _, _, err := Pulls(t.Context(), testenv.Project(t, map[string]string{
		"WORKSPACE":  `workspace(name = "com.acme.shop")`,
		"tools.star": `bad = mount("//:tool", environment = "scratch")`,
		"BUILD": `load("//:tools.star", "bad")
` + envRules + `task(name = "app", base = "busybox", tool_caches = lambda ctx: [bad], steps = [run(["true"])])`,
	}), Request{Dir: "/project", ExecPlatform: imgspecv1.Platform{OS: "linux", Architecture: "amd64"}})
	want := `/project/tools.star:1:12: mount: environment "scratch": as a .star file is loaded, labels must ` +
		`start with "//"`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Pulls = %v; want an error with %s", err, want)
	}
}

// TestLoadFindsAPackageWithAFileNamedBuild checks the guarded lookup that binding shares with the loader: BUILD.vms
// alone is a package's BUILD file, and a directory named BUILD is none.
func TestLoadFindsAPackageWithAFileNamedBuild(t *testing.T) {
	fsys := afero.NewMemMapFs()
	testenv.Must(t, afero.WriteFile(fsys, "/project/vms/BUILD.vms", nil, 0o644))
	testenv.Must(t, fsys.MkdirAll("/project/dir/BUILD", 0o755))
	w := &workspace{fs: fsys, root: "/project"}
	if got, err := w.findBuildFile("/project/vms"); err != nil || got != "/project/vms/BUILD.vms" {
		t.Errorf("findBuildFile(vms) = %q, %v; want its BUILD.vms", got, err)
	}
	if _, err := w.findBuildFile("/project/dir"); err == nil {
		t.Error("findBuildFile(dir) found a directory named BUILD")
	} else if _, none := errors.AsType[*noBuildFileError](err); !none {
		t.Errorf("findBuildFile(dir) = %v; want no BUILD file", err)
	}
}
