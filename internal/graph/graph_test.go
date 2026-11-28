package graph

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vamos-build/vamos/internal/cache"
	"github.com/vamos-build/vamos/internal/fileset"
	"github.com/vamos-build/vamos/internal/testenv"

	"github.com/opencontainers/go-digest"
)

// testSelection returns a compiled selection of the files include and exclude select, the defaults changed by change.
func testSelection(t *testing.T, include, exclude []string, change func(sel *fileset.Selection)) *fileset.Selection {
	t.Helper()
	sel := fileset.DefaultSelection()
	sel.Include, sel.Exclude = include, exclude
	if change != nil {
		change(sel)
	}
	testenv.Must(t, sel.Compile(testenv.ProjectDir))
	return sel
}

// testGraph returns a valid graph that uses every kind of node and step:
// a glob's files, built by a task on a pulled image, are added to a layer, which an index lists.
func testGraph(t *testing.T) *Graph {
	t.Helper()
	from := func(ref Ref) *Ref { return &ref }
	return &Graph{
		Version:      Version,
		ExecPlatform: "linux/amd64",
		Nodes: []Node{
			{Label: "src", Desc: `glob "src"`, Source: &Source{
				Tree: cache.Blob{Digest: digest.FromString("tree"), Size: 4},
			}},
			{Label: "busybox", Desc: `pull "busybox"`, Target: "//:busybox platform=linux/amd64", Pull: &Pull{
				Image:    "docker.io/library/busybox:1.36",
				Platform: "linux/amd64",
				Digest:   digest.FromString("index"),
			}},
			{Label: "build", Desc: `task "build"`, Target: `//:build platform=linux/amd64 mode="debug"`, Task: &Task{
				Base: 1,
				Steps: []Step{
					{Op: OpAdd, Display: `add("src", "/src")`, From: from(0), Dest: "/src"},
					{
						Op:      OpRun,
						Display: `run(["make"], secrets=[secret("token", env="TOKEN")])`,
						Argv:    []string{"make"},
						Secrets: []Secret{{ID: "token", Env: "TOKEN"}, {ID: "key", File: "/run/secrets/key"}},
					},
				},
				Output: &Output{Source: "/out", Selection: testSelection(t, []string{"."}, nil, nil)},
				ToolCaches: []Mount{
					{Path: "/cache/go-build", Label: "//tools:go-build", Owner: 1000, Group: 1000},
					{Path: "/root/go/pkg/mod", Label: "//:go-mod", Environment: from(1)},
				},
			}},
			{Label: "app", Desc: `layer "app"`, Layer: &Layer{
				Base:     1,
				Platform: "linux/amd64",
				Steps: []Step{
					{Op: OpAdd, Display: `add("build", "$APP")`, From: from(2), Dest: "$APP", Owner: "app"},
					{Op: OpEnv, Display: `env(A="1")`, Vars: []string{"A=1"}},
					{Op: OpBuildEnv, Display: `build_env(B="$A")`, Vars: []string{"B=$A"}},
					{Op: OpWorkdir, Display: `workdir("/app")`, Dir: "/app"},
				},
				Command:    []string{"/app/server"},
				Entrypoint: &[]string{"/bin/run"},
			}},
			{Label: "all", Desc: `index "all"`, Index: &Index{Manifests: []Ref{3}}},
		},
		Roots: []Ref{4},
	}
}

// TestGraphValidate checks each rule of validate, on graphs that a BUILD file can't make.
func TestGraphValidate(t *testing.T) {
	tests := []struct {
		name   string
		change func(g *Graph)
		want   string // in the error; "" for none
	}{
		{
			name:   "valid",
			change: func(g *Graph) {},
		},
		{
			name:   "another version",
			change: func(g *Graph) { g.Version = 0 },
			want:   fmt.Sprintf("invalid build graph: version 0, want %d", Version),
		},
		{
			name:   "no kind",
			change: func(g *Graph) { g.Nodes[0].Source = nil },
			want:   `node 0 (glob "src"): it sets 0 kinds, want 1`,
		},
		{
			name:   "two kinds",
			change: func(g *Graph) { g.Nodes[1].Source = &Source{} },
			want:   `node 1 (pull "busybox"): it sets 2 kinds, want 1`,
		},
		{
			name:   "a ref to a later node",
			change: func(g *Graph) { g.Nodes[3].Layer.Base = 3 },
			want:   `node 3 (layer "app"): base is 3, which isn't an earlier node`,
		},
		{
			name:   "a base of the wrong kind",
			change: func(g *Graph) { g.Nodes[3].Layer.Base = 0 },
			want:   `node 3 (layer "app"): base is a source, want pull or layer`,
		},
		{
			name:   "a base for another platform",
			change: func(g *Graph) { g.Nodes[3].Layer.Platform = "linux/arm64" },
			want:   `node 3 (layer "app"): its base is for linux/amd64, not linux/arm64`,
		},
		{
			name:   "a platform not normalized",
			change: func(g *Graph) { g.Nodes[1].Pull.Platform = "linux/arm64/v8" },
			want:   `platform "linux/arm64/v8" isn't normalized; want "linux/arm64"`,
		},
		{
			name:   "an image without a tag",
			change: func(g *Graph) { g.Nodes[1].Pull.Image = "docker.io/library/busybox" },
			want:   `image "docker.io/library/busybox" has no tag`,
		},
		{
			name:   "a pin that isn't a digest",
			change: func(g *Graph) { g.Nodes[1].Pull.Digest = "sha256:1234" },
			want:   `image "docker.io/library/busybox:1.36" is pinned to "sha256:1234": invalid checksum digest length`,
		},
		{
			name:   "a pin that isn't a sha256 digest",
			change: func(g *Graph) { g.Nodes[1].Pull.Digest = digest.SHA512.FromString("index") },
			want:   `", not a sha256 digest`,
		},
		{
			name:   "a source tree that isn't a digest",
			change: func(g *Graph) { g.Nodes[0].Source.Tree = cache.Blob{} },
			want:   `node 0 (glob "src"):`,
		},
		{
			name:   "a relative source",
			change: func(g *Graph) { g.Nodes[2].Task.Output.Source = "out" },
			want:   `node 2 (task "build"): source "out" isn't absolute`,
		},
		{
			name: "a selection that doesn't compile",
			change: func(g *Graph) {
				g.Nodes[2].Task.Output.Selection = &fileset.Selection{Include: []string{"../x"}, ModeMask: 0o755,
					MaxFileCount: 1, MaxFileSize: 1, MaxTotalSize: 1}
			},
			want: `include "../x" is outside /out`,
		},
		{
			name:   "an add from scratch",
			change: func(g *Graph) { *g.Nodes[3].Layer.Steps[0].From = Scratch },
			want:   "steps[0] (add(\"build\", \"$APP\")): from is -1, which isn't an earlier node",
		},
		{
			name:   "an add from a task without output",
			change: func(g *Graph) { g.Nodes[2].Task.Output = nil },
			want:   "from is a task without output",
		},
		{
			name:   "an unknown op",
			change: func(g *Graph) { g.Nodes[2].Task.Steps[1].Op = "copy" },
			want:   `unknown op "copy"`,
		},
		{
			name:   "a field of another op",
			change: func(g *Graph) { g.Nodes[2].Task.Steps[1].Dest = "/x" },
			want:   "it sets fields that run doesn't use",
		},
		{
			name:   "secrets on a step other than run",
			change: func(g *Graph) { g.Nodes[3].Layer.Steps[1].Secrets = []Secret{{ID: "t", Env: "T"}} },
			want:   "it sets fields that env doesn't use",
		},
		{
			name:   "a secret given neither way",
			change: func(g *Graph) { g.Nodes[2].Task.Steps[1].Secrets[0].Env = "" },
			want:   `secret "token" must give env or file, but not both`,
		},
		{
			name:   "a secret ID a mount would misread",
			change: func(g *Graph) { g.Nodes[2].Task.Steps[1].Secrets[0].ID = "a=b" },
			want:   `secret id "a=b" must be letters`,
		},
		{
			name:   "a secret file that isn't clean",
			change: func(g *Graph) { g.Nodes[2].Task.Steps[1].Secrets[1].File = "/run/../key" },
			want:   `file "/run/../key" must be a clean absolute path`,
		},
		{
			name:   "a secret file with a comma",
			change: func(g *Graph) { g.Nodes[2].Task.Steps[1].Secrets[1].File = "/run/a,b" },
			want:   `file "/run/a,b" must not contain ","`,
		},
		{
			name:   "two secrets in one file",
			change: func(g *Graph) { g.Nodes[2].Task.Steps[1].Secrets[0] = Secret{ID: "t", File: "/run/secrets/key"} },
			want:   "two secrets give file /run/secrets/key",
		},
		{
			name:   "NUL in an entrypoint",
			change: func(g *Graph) { *g.Nodes[3].Layer.Entrypoint = []string{"a\x00"} },
			want:   "NUL",
		},
		{
			name:   "an empty argv",
			change: func(g *Graph) { g.Nodes[2].Task.Steps[1].Argv = nil },
			want:   "argv is empty",
		},
		{
			name:   "a variable given twice",
			change: func(g *Graph) { g.Nodes[3].Layer.Steps[1].Vars = []string{"A=1", "A=2"} },
			want:   `variable "A" is given twice`,
		},
		{
			name:   "a variable that refers badly",
			change: func(g *Graph) { g.Nodes[3].Layer.Steps[1].Vars = []string{"A=${"} },
			want:   `A: "${" must be followed`,
		},
		{
			name:   "a relative workdir",
			change: func(g *Graph) { g.Nodes[3].Layer.Steps[3].Dir = "app" },
			want:   `path "app" must be an absolute path`,
		},
		{
			name:   "a NUL byte",
			change: func(g *Graph) { g.Nodes[3].Layer.Command = []string{"a\x00"} },
			want:   `node 3 (layer "app"): "a\x00" holds a NUL byte`,
		},
		{
			name:   "an index without manifests",
			change: func(g *Graph) { g.Nodes[4].Index.Manifests = nil },
			want:   "an index has no manifests",
		},
		{
			name:   "an index with two manifests for a platform",
			change: func(g *Graph) { g.Nodes[4].Index.Manifests = []Ref{1, 3} },
			want:   "two manifests are for linux/amd64",
		},
		{
			name:   "no roots",
			change: func(g *Graph) { g.Roots = nil },
			want:   "invalid build graph: it has no roots",
		},
		{
			name:   "a root twice",
			change: func(g *Graph) { g.Roots = []Ref{4, 4} },
			want:   "invalid build graph: node 4 is a root twice",
		},
		{
			name:   "a tool cache at a relative path",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Path = "cache" },
			want:   `node 2 (task "build"): tool cache path "cache" must be an absolute path`,
		},
		{
			name:   "a tool cache at /",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Path = "/" },
			want:   `tool cache path "/" must not be the root directory`,
		},
		{
			name:   "a tool cache with a NUL byte",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Path = "/cache\x00" },
			want:   "must not contain a NUL byte",
		},
		{
			name:   "a tool cache that contains a file buildah binds",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Path = "/etc" },
			want:   `tool cache path "/etc" contains /etc/hosts`,
		},
		{
			name:   "two tool caches at one path",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[1].Path = "/cache/go-build" },
			want:   "tool caches at /cache/go-build and /cache/go-build aren't sorted by path, or are at one path",
		},
		{
			name:   "tool caches out of order",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[1].Path = "/a" },
			want:   "tool caches at /cache/go-build and /a aren't sorted by path",
		},
		{
			name:   "one tool cache at two paths",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[1].Label = "//tools:go-build" },
			want:   "tool cache //tools:go-build is mounted twice, at /cache/go-build and /root/go/pkg/mod",
		},
		{
			name:   "nested tool caches",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[1].Path = "/cache/go-build/mod" },
			want:   "tool cache //:go-mod at /cache/go-build/mod is within //tools:go-build at /cache/go-build",
		},
		{
			name: "nested tool caches with another between them",
			change: func(g *Graph) {
				caches := &g.Nodes[2].Task.ToolCaches
				*caches = append((*caches)[:1], Mount{Path: "/cache/go-build-x", Label: "//:x"},
					Mount{Path: "/cache/go-build/mod", Label: "//:mod"})
			},
			want: "tool cache //:mod at /cache/go-build/mod is within //tools:go-build at /cache/go-build",
		},
		{
			name:   "a tool cache without a label",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Label = "" },
			want:   `tool cache "" at /cache/go-build isn't a canonical label`,
		},
		{
			name:   "a tool cache whose label isn't canonical",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Label = "//tools/../x:go-build" },
			want:   "isn't a canonical label",
		},
		{
			name:   "a tool cache of the root package spelled with a dot",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Label = "//.:go-build" },
			want:   "isn't a canonical label",
		},
		{
			name:   "a tool cache whose label holds a NUL byte",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Label = "//tools:go\x00build" },
			want:   "isn't a canonical label",
		},
		{
			name:   "a tool cache whose label isn't UTF-8",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Label = "//tools:go\xc3" },
			want:   "isn't a canonical label",
		},
		{
			name:   "a tool cache whose path isn't UTF-8",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Path = "/cache\xc3" },
			want:   "must be UTF-8",
		},
		{
			name:   "a tool cache named scratch",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Label = "//tools:scratch" },
			want:   "isn't a canonical label",
		},
		{
			name:   "a tool cache of a package whose directory's name holds a colon",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Label = "//tools:v2:go-build" },
		},
		{
			name:   "a tool cache's owner out of range",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Owner = MaxID + 1 },
			want:   "tool cache //tools:go-build's owner and group, 4294967295 and 1000, must be from 0 to 4294967294",
		},
		{
			name: "tool caches on a node with no run() step",
			change: func(g *Graph) {
				g.Nodes[3].Layer.ToolCaches = []Mount{{Path: "/cache", Label: "//:tool"}}
			},
			want: `node 3 (layer "app"): it mounts tool caches but has no run() step to lend them to`,
		},
		{
			name:   "an environment that is no base",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Environment = new(Ref(0)) },
			want: `node 2 (task "build"): tool cache //tools:go-build's environment is node 0 (glob "src"), ` +
				"which isn't among its bases",
		},
		{
			name:   "an environment that is the node itself",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Environment = new(Ref(2)) },
			want: `node 2 (task "build"): tool cache //tools:go-build's environment is 2, ` +
				"which isn't an earlier node",
		},
		{
			name:   "scratch as an environment",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Environment = new(Ref(Scratch)) },
			want:   "tool cache //tools:go-build's environment is -1, which isn't an earlier node",
		},
		{
			name:   "an environment that names no node",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Environment = new(Ref(99)) },
			want:   "tool cache //tools:go-build's environment is 99, which isn't an earlier node",
		},
		{
			name:   "a negative environment",
			change: func(g *Graph) { g.Nodes[2].Task.ToolCaches[0].Environment = new(Ref(-2)) },
			want:   "tool cache //tools:go-build's environment is -2, which isn't an earlier node",
		},
		{
			name: "an environment on a sibling branch",
			change: func(g *Graph) {
				// The layer app, on busybox too, is no base of the task build, though both are built on busybox.
				g.Nodes[3].Layer.Steps = append(g.Nodes[3].Layer.Steps,
					Step{Op: OpRun, Display: "run", Argv: []string{"x"}})
				g.Nodes[3].Layer.ToolCaches = []Mount{
					{Path: "/cache", Label: "//:tool", Environment: new(Ref(2))},
				}
			},
			want: `node 3 (layer "app"): tool cache //:tool's environment is node 2 (task "build"), ` +
				"which isn't among its bases",
		},
		{
			name:   "a root that names no node",
			change: func(g *Graph) { g.Roots = []Ref{5} },
			want:   "invalid build graph: root 0 is 5, which names no node",
		},
		{
			name:   "a node no root uses",
			change: func(g *Graph) { g.Roots = []Ref{3} },
			want:   `invalid build graph: node 4 (index "all") is used by no root`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := testGraph(t)
			tt.change(g)
			err := g.Validate()
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("validate() = %v, want no error", err)
			case tt.want != "" && err == nil:
				t.Fatalf("validate() = nil, want error containing %q", tt.want)
			case tt.want != "" && !strings.Contains(err.Error(), tt.want):
				t.Fatalf("validate() = %q, want it to contain %q", err, tt.want)
			}
		})
	}
}

// TestGraphValidateManyToolCaches checks that tool caches, as a client could send a coordinator within its limit on a
// graph's size, validate in time that grows with their size, not with its square: many caches, or one deep path.
func TestGraphValidateManyToolCaches(t *testing.T) {
	const n = 100_000
	many := make([]Mount, n)
	for i := range many {
		many[i] = Mount{Path: fmt.Sprintf("/cache/%06d/c", i), Label: fmt.Sprintf("//:c%06d", i)}
	}
	for _, tc := range []struct {
		name   string
		caches []Mount
	}{
		{name: "many caches", caches: many},
		{
			name:   "one deep path",
			caches: []Mount{{Path: strings.Repeat("/a", 1_000_000), Label: "//:deep"}},
		},
		{
			name: "deep caches side by side",
			caches: []Mount{
				{Path: strings.Repeat("/a", 500_000), Label: "//:one"},
				{Path: strings.Repeat("/a", 500_000) + "b", Label: "//:two"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGraph(t)
			g.Nodes[2].Task.ToolCaches = tc.caches
			start := time.Now()
			if err := g.Validate(); err != nil {
				t.Fatal(err)
			}
			// Quadratic checks take many seconds, or hours; these take well under one, even under -race.
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("validating took %v", took)
			}
		})
	}
}

// TestGraphValidateDeepEnvironments checks that a deep chain of layers, each naming the chain's root as the environment
// of its cache, as a client could send a coordinator, validates in time that grows with the chain's length, not with
// its square, and with no call per layer on the stack.
func TestGraphValidateDeepEnvironments(t *testing.T) {
	const n = 100_000
	g := &Graph{Version: Version, ExecPlatform: "linux/amd64", Nodes: []Node{
		{Label: "base", Desc: `pull "base"`, Pull: &Pull{Image: "docker.io/library/busybox:1.36",
			Platform: "linux/amd64"}},
	}}
	run := []Step{{Op: OpRun, Display: "run", Argv: []string{"true"}}}
	for i := 1; i <= n; i++ {
		g.Nodes = append(g.Nodes, Node{Label: fmt.Sprintf("l%d", i), Desc: fmt.Sprintf("layer %d", i), Layer: &Layer{
			Base:       Ref(i - 1),
			Platform:   "linux/amd64",
			Steps:      run,
			ToolCaches: []Mount{{Path: "/cache", Label: "//:tool", Environment: new(Ref(0))}},
		}})
	}
	g.Roots = []Ref{n}
	start := time.Now()
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	// As TestGraphValidateManyToolCaches allows: a quadratic check takes far longer.
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("validating took %v", took)
	}
}

// TestGraphValidateRefusesASiblingLayer checks that an environment must be an ancestor, not any earlier pull or layer:
// a layer built on the same pull as the mounting task's base is refused.
func TestGraphValidateRefusesASiblingLayer(t *testing.T) {
	g := &Graph{Version: Version, ExecPlatform: "linux/amd64", Nodes: []Node{
		{Label: "base", Desc: `pull "base"`, Pull: &Pull{Image: "docker.io/library/busybox:1.36",
			Platform: "linux/amd64"}},
		{Label: "tools", Desc: `layer "tools"`, Layer: &Layer{Base: 0, Platform: "linux/amd64"}},
		{Label: "other", Desc: `layer "other"`, Layer: &Layer{Base: 0, Platform: "linux/amd64"}},
		{Label: "check", Desc: `task "check"`, Task: &Task{
			Base:       1,
			Steps:      []Step{{Op: OpRun, Display: "run", Argv: []string{"true"}}},
			ToolCaches: []Mount{{Path: "/cache", Label: "//:tool", Environment: new(Ref(2))}},
		}},
	}, Roots: []Ref{3, 2}}
	want := `invalid build graph: node 3 (task "check"): tool cache //:tool's environment is node 2 (layer "other"), ` +
		"which isn't among its bases"
	if err := g.Validate(); err == nil || err.Error() != want {
		t.Errorf("Validate() = %v; want %s", err, want)
	}
	g.Nodes[3].Task.ToolCaches[0].Environment = new(Ref(1))
	testenv.Must(t, g.Validate())
}

// TestGraphEnvironmentRefZero checks that Ref 0, a node like any other, is an environment, and not taken for the
// default, through a JSON round trip.
func TestGraphEnvironmentRefZero(t *testing.T) {
	g := &Graph{Version: Version, ExecPlatform: "linux/amd64", Nodes: []Node{
		{Label: "base", Desc: `pull "base"`, Pull: &Pull{Image: "docker.io/library/busybox:1.36",
			Platform: "linux/amd64"}},
		{Label: "tools", Desc: `layer "tools"`, Layer: &Layer{Base: 0, Platform: "linux/amd64"}},
		{Label: "check", Desc: `task "check"`, Task: &Task{
			Base:       1,
			Steps:      []Step{{Op: OpRun, Display: "run", Argv: []string{"true"}}},
			ToolCaches: []Mount{{Path: "/cache", Label: "//:tool", Environment: new(Ref(0))}},
		}},
	}, Roots: []Ref{2}}
	got, err := Decode(Encode(g))
	if err != nil {
		t.Fatal(err)
	}
	if env := got.Nodes[2].Task.ToolCaches[0].Environment; env == nil || *env != 0 {
		t.Errorf("decoded environment = %v, want node 0", env)
	}
}

// TestGraphMountEncoding checks that a mount encodes as one flat entry, as earlier graphs encoded a tool cache, with
// its environment beside it only when it names one.
func TestGraphMountEncoding(t *testing.T) {
	g := testGraph(t)
	encoded := string(Encode(g))
	want := `"tool_caches":[{"path":"/cache/go-build","label":"//tools:go-build","owner":1000,"group":1000},` +
		`{"path":"/root/go/pkg/mod","label":"//:go-mod","owner":0,"group":0,"environment":1}]`
	if !strings.Contains(encoded, want) {
		t.Errorf("encoded graph =\n%s\nwant it to hold\n%s", encoded, want)
	}
	got := testGraph(t).Nodes[2].ToolCaches()
	wantCaches := []ToolCache{
		{Path: "/cache/go-build", Label: "//tools:go-build", Owner: 1000, Group: 1000},
		{Path: "/root/go/pkg/mod", Label: "//:go-mod"},
	}
	if !reflect.DeepEqual(got, wantCaches) {
		t.Errorf("ToolCaches() = %v, want %v", got, wantCaches)
	}
}

// TestGraphRefusesVersion5 checks that a graph of version 5, whose mounts name no environment, is refused, so that an
// executor never builds it without the environments a client of this version would give.
func TestGraphRefusesVersion5(t *testing.T) {
	g := testGraph(t)
	g.Version = 5
	g.Nodes[2].Task.ToolCaches[1].Environment = nil // as a client of version 5 encoded it
	if _, err := Decode(Encode(g)); err == nil || !strings.Contains(err.Error(), "version 5, want 6") {
		t.Errorf("Decode() = %v, want version 5 refused", err)
	}
}

// TestGraphRoundTrip checks that a graph decodes as it was encoded, ready to run: its selections compiled.
func TestGraphRoundTrip(t *testing.T) {
	g := testGraph(t)
	got, err := Decode(Encode(g))
	if err != nil {
		t.Fatal(err)
	}
	// DeepEqual compares the selections' compiled patterns too, which decoding leaves out.
	if !reflect.DeepEqual(got, g) {
		t.Errorf("decoded graph =\n%s\nwant\n%s", Encode(got), Encode(g))
	}
}
