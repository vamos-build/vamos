package sched

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/vamos-build/vamos/internal/cache"
	"github.com/vamos-build/vamos/internal/graph"
	"github.com/vamos-build/vamos/internal/testenv"

	"github.com/opencontainers/go-digest"
)

// environmentGraph returns a graph that pulls example.com/base:v1, node 0, builds the layer tools on it, node 1, and
// the layer source on that, node 2, and runs the task app on source, node 3, which mounts the cache //:tool with
// environment, nil for its base, and //:other on its base.
func environmentGraph(t *testing.T, exec string, environment *graph.Ref) *graph.Graph {
	t.Helper()
	run := []graph.Step{{Op: graph.OpRun, Display: `run(["make"])`, Argv: []string{"make"}}}
	g := &graph.Graph{Version: graph.Version, ExecPlatform: exec, Roots: []graph.Ref{3}, Nodes: []graph.Node{
		{Label: "base", Desc: `pull "base"`, Pull: &graph.Pull{Image: "example.com/base:v1", Platform: "linux/amd64"}},
		{Label: "tools", Desc: `layer "tools"`, Layer: &graph.Layer{Base: 0, Platform: "linux/amd64", Steps: run}},
		{Label: "source", Desc: `layer "source"`, Layer: &graph.Layer{Base: 1, Platform: "linux/amd64", Steps: run}},
		{Label: "app", Desc: `task "app"`, Task: &graph.Task{Base: 2, Steps: run, ToolCaches: []graph.Mount{
			{Path: "/other", Label: "//:other"},
			{Path: "/tool", Label: "//:tool", Environment: environment},
		}}},
	}}
	testenv.Must(t, g.Validate())
	return g
}

// runGraph runs g with the fake Runner f on the store m, with opts, failing the test if the run fails.
func runGraph(t *testing.T, g *graph.Graph, m *cache.Memory, f execution, opts Options) {
	t.Helper()
	b := Backend{Content: m, Records: m, Checker: f, Runner: NewSharing(f, m, m)}
	if _, err := New(g, b, &recordedEvents{}, opts).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestSchedulerCacheEnvironments checks that each request carries the environment of each cache its target mounts, by
// label: the image ID of the node a mount names, or of the target's base, outside the key, which is the same with an
// environment named or not, and the same as before environments were.
func TestSchedulerCacheEnvironments(t *testing.T) {
	var keys []digest.Digest
	for _, environment := range []*graph.Ref{nil, new(graph.Ref(1)), new(graph.Ref(2))} {
		m, f := fakeFixture(t)
		runGraph(t, environmentGraph(t, "linux/amd64", environment), m, f, Options{Bound: 1})
		if len(f.requests) != 3 {
			t.Fatalf("the Runner ran %d targets, want 3", len(f.requests))
		}
		tools, source, app := f.requests[0], f.requests[1], f.requests[2]
		named := app.Action.Base // source's image, the default
		if environment != nil && *environment == 1 {
			named = digest.FromString("image for " + tools.Key.String()).Encoded()
		}
		want := map[string]string{"//:other": app.Action.Base, "//:tool": named}
		if !maps.Equal(app.CacheEnvironments, want) {
			t.Errorf("with environment %v, app's request names %v; want %v", environment, app.CacheEnvironments, want)
		}
		if app.Action.Base != digest.FromString("image for "+source.Key.String()).Encoded() {
			t.Errorf("app's base is %s, not source's image", app.Action.Base)
		}
		if tools.CacheEnvironments != nil || source.CacheEnvironments != nil {
			t.Errorf("targets mounting no cache name environments %v and %v", tools.CacheEnvironments,
				source.CacheEnvironments)
		}
		keys = append(keys, app.Key)
	}
	// The key that app had before mounts named environments, computed at the commit before them, on its graph of
	// version 5 without environments: no environment, named or not, changes it.
	const before = "sha256:b285b70de5d3c5f6f10c7dd0ce3c40aa10650750d100123d309988250e09183d"
	for i, key := range keys {
		if key.String() != before {
			t.Errorf("app's key with environment %d is %s; want %s, as before environments", i, key, before)
		}
	}
}

// TestSchedulerScratchCacheEnvironments checks that a target on scratch keeps its cache apart by the platform its steps
// run for: a task's run platform, the executor's, which leaves its key as it was,
// and a layer's image platform, emulated or not.
func TestSchedulerScratchCacheEnvironments(t *testing.T) {
	run := []graph.Step{{Op: graph.OpRun, Display: `run(["make"])`, Argv: []string{"make"}}}
	mounts := []graph.Mount{{Path: "/cache", Label: "//:tool"}}
	var keys []digest.Digest
	for _, exec := range []string{"linux/amd64", "linux/arm64"} {
		g := &graph.Graph{Version: graph.Version, ExecPlatform: exec, Roots: []graph.Ref{0}, Nodes: []graph.Node{
			{Label: "app", Desc: `task "app"`, Task: &graph.Task{Base: graph.Scratch, Steps: run, ToolCaches: mounts}},
		}}
		testenv.Must(t, g.Validate())
		m, f := fakeFixture(t)
		runGraph(t, g, m, f, Options{Bound: 1})
		if want := map[string]string{"//:tool": "scratch/" + exec}; !maps.Equal(f.requests[0].CacheEnvironments, want) {
			t.Errorf("on %s, the task names %v; want %v", exec, f.requests[0].CacheEnvironments, want)
		}
		keys = append(keys, f.requests[0].Key)
	}
	if keys[0] != keys[1] {
		t.Errorf("the task's key differs between executors: %s and %s", keys[0], keys[1])
	}

	g := &graph.Graph{Version: graph.Version, ExecPlatform: "linux/amd64", Roots: []graph.Ref{0}, Nodes: []graph.Node{
		{Label: "tools", Desc: `layer "tools"`, Layer: &graph.Layer{
			Base: graph.Scratch, Platform: "linux/arm64", Steps: run, ToolCaches: mounts,
		}},
	}}
	testenv.Must(t, g.Validate())
	m, f := fakeFixture(t)
	runGraph(t, g, m, f, Options{Bound: 1, OptIn: true, Emulate: true})
	req := f.requests[0]
	if want := map[string]string{"//:tool": "scratch/linux/arm64"}; !req.Emulated ||
		!maps.Equal(req.CacheEnvironments, want) {
		t.Errorf("the emulated layer names %v, emulated %v; want %v, emulated", req.CacheEnvironments, req.Emulated,
			want)
	}
}

// TestNormalPlatform checks that a platform is named in its normalized form, so that linux/arm64/v8 and linux/arm64
// choose one cache.
func TestNormalPlatform(t *testing.T) {
	for platform, want := range map[string]string{
		"linux/arm64/v8": "linux/arm64",
		"linux/arm64":    "linux/arm64",
		"linux/arm":      "linux/arm/v7",
		"linux/amd64":    "linux/amd64",
	} {
		if got := normalPlatform(platform); got != want {
			t.Errorf("normalPlatform(%s) = %s; want %s", platform, got, want)
		}
	}
}

// TestSchedulerSameImageSameEnvironment checks that two labels whose nodes are one image, a layer that adds nothing
// to its base's files being made once, name one environment.
func TestSchedulerSameImageSameEnvironment(t *testing.T) {
	// tools and also are two nodes with one configuration of steps, so one key and one image.
	run := []graph.Step{{Op: graph.OpRun, Display: `run(["make"])`, Argv: []string{"make"}}}
	g := &graph.Graph{Version: graph.Version, ExecPlatform: "linux/amd64", Roots: []graph.Ref{3, 4}}
	g.Nodes = []graph.Node{
		{Label: "base", Desc: `pull "base"`, Pull: &graph.Pull{Image: "example.com/base:v1", Platform: "linux/amd64"}},
		{Label: "tools", Desc: `layer "tools"`, Layer: &graph.Layer{Base: 0, Platform: "linux/amd64", Steps: run}},
		{Label: "also", Desc: `layer "also"`, Layer: &graph.Layer{Base: 0, Platform: "linux/amd64", Steps: run}},
		{Label: "a", Desc: `task "a"`, Task: &graph.Task{Base: 1, Steps: []graph.Step{
			{Op: graph.OpRun, Display: `run(["a"])`, Argv: []string{"a"}},
		}, ToolCaches: []graph.Mount{
			{Path: "/tool", Label: "//:tool", Environment: new(graph.Ref(1))},
		}}},
		{Label: "b", Desc: `task "b"`, Task: &graph.Task{Base: 2, Steps: []graph.Step{
			{Op: graph.OpRun, Display: `run(["b"])`, Argv: []string{"b"}},
		}, ToolCaches: []graph.Mount{
			{Path: "/tool", Label: "//:tool", Environment: new(graph.Ref(2))},
		}}},
	}
	testenv.Must(t, g.Validate())
	m, f := fakeFixture(t)
	runGraph(t, g, m, f, Options{Bound: 1})
	var envs []string
	for _, req := range f.requests {
		if env, ok := req.CacheEnvironments["//:tool"]; ok {
			envs = append(envs, env)
		}
	}
	tools := digest.FromString("image for " + f.requests[0].Key.String()).Encoded()
	if len(envs) != 2 || envs[0] != tools || envs[1] != tools {
		t.Errorf("a and b, on tools and also, one image, name environments %v; want tools's image %s twice", envs,
			tools)
	}
}

// provenanceRunner is a fake Runner whose results record, as the local Runner's provenance does, the environment of
// each cache its request mounts, and which holds a target that mounts caches until release is closed.
type provenanceRunner struct {
	*fakeRunner
	release chan struct{}
	held    chan digest.Digest // the key of each target it holds, as it begins to
}

func (p provenanceRunner) Run(ctx context.Context, req Request, ev Output) (*Report, error) {
	if req.Action.Kind == KindResolve || len(req.Action.ToolCaches) == 0 {
		return p.fakeRunner.Run(ctx, req, ev)
	}
	select {
	case p.held <- req.Key:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	rep, err := p.fakeRunner.Run(ctx, req, ev)
	if err != nil {
		return nil, err
	}
	rep.Result.Provenance = &cache.Provenance{}
	for _, c := range req.Action.ToolCaches {
		rep.Result.Provenance.ToolCaches = append(rep.Result.Provenance.ToolCaches,
			cache.ToolCacheUse{Label: c.Label, Environment: "sha256:" + req.CacheEnvironments[c.Label]})
	}
	return rep, nil
}

// TestSchedulerJoinedEnvironment checks that two jobs whose targets have one key but name different environments
// share one attempt, which keeps the cache of the environment its own job named, and whose result, with that
// environment in its provenance, the other job gets.
func TestSchedulerJoinedEnvironment(t *testing.T) {
	m, f := fakeFixture(t)
	p := provenanceRunner{fakeRunner: f, release: make(chan struct{}), held: make(chan digest.Digest, 1)}
	s := NewSharing(p, m, m)
	backend := Backend{Content: m, Records: m, Checker: p, Runner: s}
	done := make(chan error, 2)
	start := func(environment *graph.Ref) {
		g := environmentGraph(t, "linux/amd64", environment)
		go func() { _, err := New(g, backend, &recordedEvents{}, Options{Bound: 1}).Run(t.Context()); done <- err }()
	}
	start(new(graph.Ref(1))) // names tools, and starts app's attempt
	var held digest.Digest
	select {
	case held = <-p.held:
	case err := <-done:
		t.Fatalf("the first job ended, with %v, before app's attempt began", err)
	case <-time.After(5 * time.Second):
		t.Fatal("app's attempt didn't begin in time")
	}
	start(nil) // names source, by default, and joins it, in flight
	waitFor(t, func() bool { return s.AttachedTo(held) == 2 })
	close(p.release)
	testenv.Must(t, <-done)
	testenv.Must(t, <-done)
	apps := 0
	var key digest.Digest
	for _, req := range f.requests {
		if len(req.Action.ToolCaches) > 0 {
			apps, key = apps+1, req.Key
		}
	}
	if apps != 1 || key != held {
		t.Fatalf("app ran %d times; want once, the attempt that was held and joined", apps)
	}
	tools := digest.FromString("image for " + f.requests[0].Key.String()).Encoded()
	result, err := m.Result(t.Context(), key)
	testenv.Must(t, err)
	if got := result.Provenance.ToolCaches[1]; got.Environment != "sha256:"+tools {
		t.Errorf("app's result records %+v; want the starting job's environment, tools's image", got)
	}
}

// TestSchedulerHitWithoutEnvironment checks that a result recorded before environments were keeps its provenance, with
// no environment, when a job reuses it.
func TestSchedulerHitWithoutEnvironment(t *testing.T) {
	m, f := fakeFixture(t)
	g := environmentGraph(t, "linux/amd64", new(graph.Ref(1)))
	runGraph(t, g, m, f, Options{Bound: 1})
	key := f.requests[len(f.requests)-1].Key
	result, err := m.Result(t.Context(), key)
	testenv.Must(t, err)
	result.Provenance = &cache.Provenance{ToolCaches: []cache.ToolCacheUse{{Label: "//:other"}, {Label: "//:tool"}}}
	testenv.Must(t, m.SetResult(t.Context(), key, result))
	runs := len(f.runs)
	runGraph(t, g, m, f, Options{Bound: 1})
	if len(f.runs) != runs {
		t.Fatalf("the job ran %d targets; want it to reuse them", len(f.runs)-runs)
	}
	result, err = m.Result(t.Context(), key)
	testenv.Must(t, err)
	data, _ := json.Marshal(result.Provenance.ToolCaches)
	if string(data) != `[{"label":"//:other"},{"label":"//:tool"}]` {
		t.Errorf("the reused result records %s; want both caches without environments", data)
	}
}

// TestRequestEncodesEnvironments checks that a request's environments cross as JSON, as a worker's assignment carries
// it, so that a worker that keeps caches keeps them apart as the job's own Runner would, and that its action's key is
// the same on both sides, since the environments are no part of it.
func TestRequestEncodesEnvironments(t *testing.T) {
	envs := map[string]string{"//:tool": "abc", "//:other": "scratch/linux/amd64"}
	req := Request{Action: &Action{Kind: KindTask, ToolCaches: []graph.ToolCache{{Path: "/tool", Label: "//:tool"}}},
		Workspace: "com.acme.shop", CacheEnvironments: envs}
	data, err := json.Marshal(req)
	testenv.Must(t, err)
	var decoded Request
	testenv.Must(t, json.Unmarshal(data, &decoded))
	if !maps.Equal(decoded.CacheEnvironments, envs) || decoded.Workspace != "com.acme.shop" {
		t.Errorf("%s decodes with environments %v; want %v", data, decoded.CacheEnvironments, envs)
	}
	if got, want := decoded.Action.Key(), req.Action.Key(); got != want {
		t.Errorf("the decoded action's key is %s; want %s", got, want)
	}
	// A request without environments, as a pull's resolve, encodes none.
	data, err = json.Marshal(Request{Action: &Action{Kind: KindResolve}})
	testenv.Must(t, err)
	if strings.Contains(string(data), "cache_environments") {
		t.Errorf("a request without environments encodes %s; want no cache_environments", data)
	}
}
