package features

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/spf13/afero"
	"github.com/vamos-build/vamos/internal/api"
	"github.com/vamos-build/vamos/internal/cache"
	"github.com/vamos-build/vamos/internal/graph"
	vamosremote "github.com/vamos-build/vamos/internal/remote"
	"github.com/vamos-build/vamos/internal/run"
	"github.com/vamos-build/vamos/internal/testenv"
	"go.podman.io/image/v5/docker/reference"
)

// When steps run the command line, as a user would: one step for each command, which takes the target it names
// and options for how to run it.

// What commands that send an image or files report once they have.
const (
	imageBuilt    = "Image built! "
	filesExported = "Files exported! "
)

// sentReports are what any command reports once it has sent an image, an index or files.
var sentReports = []string{" built! ", filesExported}

// option is a way to run a command, which When steps take after the target they name.
// A step fails the scenario at once given an option that its command doesn't take.
type option struct {
	name     string   // the function that made it, for a failure's message
	commands []string // the commands that take it
	apply    func(w *world, c *commandLine)
}

// commandLine is what a When step runs, as its options make it.
type commandLine struct {
	targets []string // the targets after the one the step names, which build takes
	name    string   // where save or export sends, if an option gives it, relative to the folder it sends to
	project bool     // whether name is relative to the directory that commands run in, in the project, instead
	sentBy  string   // the option that gave name
	tlsBy   string   // the option that gave --tls-verify, if one has
	traceBy string   // the option that gave --trace, if one has
	flags   []string
}

// sendingCommands are the commands that send what they build to a folder.
var sendingCommands = []string{"save", "export"}

// everyCommand are the commands that build, which When steps run with options.
var everyCommand = []string{"save", "export", "build", "push", "load", "publish"}

// everyCommandAndUpdate are everyCommand and update, which reaches registries, as they do, and builds nothing.
var everyCommandAndUpdate = append(slices.Clone(everyCommand), "update")

// everyCommandAndGraph are everyCommand and graph, which configures a graph as they do, building nothing.
var everyCommandAndGraph = append(slices.Clone(everyCommand), "graph")

// everyCommandGraphAndUpdate are everyCommand, graph and update, which configure a graph as they do.
var everyCommandGraphAndUpdate = append(slices.Clone(everyCommandAndGraph), "update")

// everyCommandGraphUpdateAndTrace are everyCommandGraphAndUpdate and trace, which reads from an executor as they do.
var everyCommandGraphUpdateAndTrace = append(slices.Clone(everyCommandGraphAndUpdate), "trace")

// everyCommandGraphUpdateTraceAndPrune are everyCommandGraphUpdateAndTrace and prune, which a coordinator runs too.
var everyCommandGraphUpdateTraceAndPrune = append(slices.Clone(everyCommandGraphUpdateAndTrace), "prune")

// to sends to the path name, relative to the folder that the command sends to,
// rather than to the target's name, with .tar for save. Save and export take it.
func to(name string) option {
	return option{"to", sendingCommands, func(w *world, c *commandLine) { c.sendTo(w, "to", name, false) }}
}

// intoTheProject saves to the path name within the directory that commands run in, in the project,
// which is kept on disk for it, rather than to a folder of the command's own. Save takes it.
// Steps about the destination then stop the scenario, since the project holds more than the command sent.
func intoTheProject(name string) option {
	return option{"intoTheProject", []string{"save"}, func(w *world, c *commandLine) {
		c.sendTo(w, "intoTheProject", name, true)
	}}
}

// sendTo makes the command send to name, within the project if project is true, as the option by says,
// failing the scenario if name is empty or another option has said where already.
func (c *commandLine) sendTo(w *world, by, name string, project bool) {
	w.t.Helper()
	if name == "" {
		w.t.Fatalf("%s() names no path to send to", by)
	}
	if c.sentBy != "" {
		w.t.Fatalf("both %s() and %s() say where to send", c.sentBy, by)
	}
	c.name, c.project, c.sentBy = name, project, by
}

// tagged records tag as the image's name in the archive, with --tag. Save takes it.
func tagged(tag string) option {
	return option{"tagged", []string{"save"}, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--tag", tag)
	}}
}

// taggedAs publishes under each of tags, with --tag for each. Publish takes it.
func taggedAs(tags ...string) option {
	return option{"taggedAs", []string{"publish"}, func(_ *world, c *commandLine) {
		for _, tag := range tags {
			c.flags = append(c.flags, "--tag", tag)
		}
	}}
}

// stampedAt gives --timestamp stamp, a time as RFC 3339 or Unix seconds give it. Every command takes it.
func stampedAt(stamp string) option {
	return option{"stampedAt", everyCommand, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--timestamp", stamp)
	}}
}

// setting gives --set for each of sets, such as "mode=debug". Every command takes it.
func setting(sets ...string) option {
	return option{"setting", everyCommand, func(_ *world, c *commandLine) {
		for _, set := range sets {
			c.flags = append(c.flags, "--set", set)
		}
	}}
}

// withSecrets gives --secret for each of secrets, such as "id=token,env=TOKEN",
// in which <outside> stands for the folder of GivenAFileOutsideTheProjectHolds. Every command takes it.
func withSecrets(secrets ...string) option {
	return option{"withSecrets", everyCommand, func(w *world, c *commandLine) {
		w.t.Helper()
		for _, secret := range secrets {
			c.flags = append(c.flags, "--secret", w.atOutside(secret))
		}
	}}
}

// forPlatform builds for platform, such as linux/arm64, with --platform. Every command takes it.
func forPlatform(platform string) option {
	return option{"forPlatform", everyCommandAndUpdate, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--platform", platform)
	}}
}

// fromTheClient pushes from the client, with --push-from=client, rather than from the executor.
// Push and publish take it.
func fromTheClient() option {
	return option{"fromTheClient", []string{"push", "publish"}, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--push-from=client")
	}}
}

// withoutTLSVerification lets Vamos itself reach a registry over plain HTTP, with --tls-verify=false.
// Every command takes it.
func withoutTLSVerification() option {
	return option{"withoutTLSVerification", everyCommandAndUpdate, func(w *world, c *commandLine) {
		c.verifyTLS(w, "withoutTLSVerification")
		c.flags = append(c.flags, "--tls-verify=false")
	}}
}

// withTLSVerification gives --tls-verify alone, which means true. Every command takes it.
func withTLSVerification() option {
	return option{"withTLSVerification", everyCommand, func(w *world, c *commandLine) {
		c.verifyTLS(w, "withTLSVerification")
		c.flags = append(c.flags, "--tls-verify")
	}}
}

// verifyTLS records that the option by gives --tls-verify, failing the scenario if another option has already.
func (c *commandLine) verifyTLS(w *world, by string) {
	w.t.Helper()
	if c.tlsBy != "" {
		w.t.Fatalf("both %s() and %s() give --tls-verify", c.tlsBy, by)
	}
	c.tlsBy = by
}

// onTheExecPlatform runs commands on platform, which EXEC_PLATFORM names, with --exec-platform. Every command
// takes it, and graph, which is configured for it.
func onTheExecPlatform(platform string) option {
	return option{"onTheExecPlatform", everyCommandAndGraph, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--exec-platform", platform)
	}}
}

// replacing replaces what the folder exported to holds, with --replace. Export takes it.
func replacing() option {
	return option{"replacing", []string{"export"}, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--replace")
	}}
}

// pinning gives --pins=policy, which says what the command does with a pull that the lockfile doesn't pin:
// record, resolve or require. Every command that builds takes it.
func pinning(policy string) option {
	return option{"pinning", everyCommand, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--pins="+policy)
	}}
}

// rebuilding runs the named targets again rather than reuse their cached results, with --rebuild. Build takes it.
func rebuilding() option {
	return option{"rebuilding", []string{"build"}, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--rebuild")
	}}
}

// withNoToolCaches gives each attempt the build starts empty tool caches of its own, with --no-tool-caches. Build takes
// it.
func withNoToolCaches() option {
	return option{"withNoToolCaches", []string{"build"}, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--no-tool-caches")
	}}
}

// alongWith names targets after the one the step names. Build takes it.
func alongWith(targets ...string) option {
	return option{"alongWith", []string{"build"}, func(_ *world, c *commandLine) {
		c.targets = append(c.targets, targets...)
	}}
}

// withFlags gives flags as they are: for an example table whose rows are themselves flags,
// or a flag that one feature alone passes, which gets an option of its own once a second passes it too.
// It fails the scenario at once given a flag that an option names, so that the option's checks apply.
// Every command takes it.
// No feature needs it yet; testing.md offers it to the next that does.
//
//nolint:unused // documented step vocabulary, kept for the scenario that needs it
func withFlags(flags ...string) option {
	return option{"withFlags", everyCommand, func(w *world, c *commandLine) {
		w.t.Helper()
		for _, flag := range flags {
			name, _, _ := strings.Cut(flag, "=")
			if len(name) > 2 && !strings.HasPrefix(name, "--") {
				name = name[:2] // a shorthand with its value attached, such as -tapp:1
			}
			if named, ok := namedFlags[name]; ok {
				w.t.Fatalf("withFlags() given %s; use %s()", flag, named)
			}
		}
		c.flags = append(c.flags, flags...)
	}}
}

// namedFlags are the options that give flags, by flag, and the step that gives -C.
//
//nolint:unused // withFlags's check, kept with it
var namedFlags = map[string]string{
	"--tag":            "tagged or taggedAs",
	"-t":               "tagged",
	"--timestamp":      "stampedAt",
	"--set":            "setting",
	"--secret":         "withSecrets",
	"--platform":       "forPlatform",
	"--exec-platform":  "onTheExecPlatform",
	"--replace":        "replacing",
	"--rebuild":        "rebuilding",
	"--no-tool-caches": "withNoToolCaches",
	"--push-from":      "fromTheClient",
	"--tls-verify":     "withTLSVerification or withoutTLSVerification",
	"-C":               "GivenIWorkIn",
	"--dir":            "GivenIWorkIn",
}

// apply applies options to the command line of command, failing the scenario if command doesn't take one.
func (w *world) apply(command string, options []option) commandLine {
	w.t.Helper()
	var c commandLine
	for _, o := range options {
		if !slices.Contains(o.commands, command) {
			w.t.Fatalf("%s doesn't take %s()", command, o.name)
		}
		o.apply(w, &c)
	}
	return c
}

// WhenISave saves target to target.tar, in a folder of the command's own, unless options say where.
// It fails the scenario if a save that succeeds wrote no image that can be read.
func (w *world) WhenISave(target string, options ...option) {
	w.t.Helper()
	c := w.apply("save", options)
	name := cmp.Or(c.name, target+".tar")
	if !c.project {
		w.save("save", target, filepath.Join(w.newDest(), name), c.flags...)
		return
	}
	if w.prepared != "" {
		w.t.Fatal("saving into the project doesn't send to the folder that Given steps prepared")
	}
	if w.cDir != "" {
		w.t.Fatal("saving into the project needs a directory within it to run in, not GivenTheCommandRunsIn")
	}
	w.onDisk = true
	fsys := w.project()
	w.onDisk = false
	w.dest, w.inProject = filepath.Join(w.root, testenv.ProjectDir, w.dir), true
	w.saveIn(fsys, "save", target, filepath.Join(w.dest, name), c.flags...)
}

// WhenIWrite saves target with write, save's deprecated earlier name, to target.tar in a folder of the command's own.
// It is a step of its own, since write is a command of its own, rather than a way of saving.
func (w *world) WhenIWrite(target string) {
	w.t.Helper()
	w.save("write", target, filepath.Join(w.newDest(), target+".tar"))
}

// save runs command, save or write, to save target to path, with flags, and reads the image it saved.
func (w *world) save(command, target, path string, flags ...string) {
	w.t.Helper()
	w.saveIn(w.project(), command, target, path, flags...)
}

// saveIn is save in the project fsys.
func (w *world) saveIn(fsys afero.Fs, command, target, path string, flags ...string) {
	w.t.Helper()
	w.sent = imageBuilt
	w.runIn(fsys, append([]string{command, target, path}, flags...)...)
	if w.err == nil {
		img, err := tarball.ImageFromPath(path, nil)
		if err != nil {
			w.t.Fatalf("reading the saved image: %v", err)
		}
		w.image, w.archive = img, path
		if w.first == nil {
			w.first = img
		}
		w.saved = append(w.saved, img)
	}
}

// WhenIPush pushes target to the image name image, in which <registry> stands for the scenario's registry,
// with :latest if it gives no tag,
// and reads back what it pushed, an image or an index, for the steps about the image or the index to check.
// It fails the scenario if a push that succeeds pushed nothing that can be read.
func (w *world) WhenIPush(target, image string, options ...option) {
	w.t.Helper()
	c := w.apply("push", options)
	w.sendsNothing("WhenIPush")
	image = w.atRegistry(image)
	w.sent = " built! " // "Image built!" or "Index built!", once what was pushed says which
	w.run(append([]string{"push", target, image}, c.flags...)...)
	if w.sentAs = w.sentName(image); w.sentAs == "" {
		return // a name that push refused, rightly, for a scenario to check
	}
	if w.err != nil {
		w.sent = ""
		return
	}
	w.readBack(image)
}

// readBack reads what the scenario's registry holds at image, an image or an index, for the steps about the image or
// the index to check, and records which the command reports sending, failing the scenario if it holds nothing.
func (w *world) readBack(image string) {
	w.t.Helper()
	ref, err := name.ParseReference(image, name.Insecure)
	if err != nil {
		w.t.Fatal(err)
	}
	desc, err := remote.Get(ref, w.readingTheRegistry()...)
	if err != nil {
		w.t.Fatalf("reading what was pushed: %v", err)
	}
	if desc.MediaType.IsIndex() {
		w.index, err = desc.ImageIndex()
		w.sent = "Index built! "
	} else {
		w.image, err = desc.Image()
		w.sent = imageBuilt
	}
	if err != nil {
		w.t.Fatalf("reading what was pushed: %v", err)
	}
}

// WhenIPublish publishes the publication target, under the tags that taggedAs gives, and reads back what it reports
// publishing last, its last image under its last tag, an image or an index, for the steps about the image or the
// index to check. It fails the scenario if a publication that succeeds reports nothing published, or published
// nothing that can be read where it reports it.
func (w *world) WhenIPublish(target string, options ...option) {
	w.t.Helper()
	c := w.apply("publish", options)
	w.sendsNothing("WhenIPublish")
	w.sent = " built! " // "Image built!" or "Index built!", once what was published says which
	w.run(append([]string{"publish", target}, c.flags...)...)
	if w.err != nil {
		w.sent = ""
		return
	}
	fields := strings.Fields(lastLine(w.stdout)) // Image built! <name> <id>
	if len(fields) != 4 || fields[1] != "built!" {
		w.t.Fatalf("stdout = %q, want its last line to report what was published", w.stdout)
	}
	w.sentAs = fields[2]
	w.readBack(fields[2])
}

// WhenILoad loads target into Docker as the image name image, with :latest if it gives no tag, and, from the
// scenario's own daemon, reads back what it loaded, for the steps about the image to check: the archive that the
// daemon loaded, whose names ThenTheArchiveNames checks. It fails the scenario if a load that succeeds loaded
// anything but one image into the scenario's daemon. What it loads into the host's daemon is removed once the
// scenario ends.
func (w *world) WhenILoad(target, image string, options ...option) {
	w.t.Helper()
	c := w.apply("load", options)
	if w.daemon == "" {
		w.t.Fatal("no Given step gave a Docker daemon to load into")
	}
	w.sendsNothing("WhenILoad")
	w.loadedBefore = 0
	if w.docker != nil {
		w.loadedBefore = len(w.docker())
	}
	if w.daemon == "host" {
		if named, err := reference.ParseNormalizedNamed(image); err == nil {
			host, name := w.dockerHost, reference.FamiliarString(reference.TagNameOnly(named))
			w.t.Cleanup(func() {
				rmi := exec.Command("docker", "--host", host, "rmi", "--force", name)
				if out, err := rmi.CombinedOutput(); err != nil {
					w.t.Logf("removing %s from Docker: %v\n%s", name, err, out)
				}
			})
		}
	}
	w.sent = imageBuilt
	w.run(append([]string{"load", target, image}, c.flags...)...)
	w.loadRan = true
	if w.sentAs = w.sentName(image); w.err != nil {
		w.sent = ""
		return
	}
	if w.docker == nil {
		return // the host's daemon, which keeps what it loads
	}
	loaded := w.docker()[w.loadedBefore:]
	if len(loaded) != 1 {
		w.t.Fatalf("Docker loaded %d images, want 1", len(loaded))
	}
	w.archive = filepath.Join(w.t.TempDir(), "loaded.tar")
	if err := os.WriteFile(w.archive, loaded[0], 0o644); err != nil {
		w.t.Fatal(err)
	}
	img, err := tarball.ImageFromPath(w.archive, nil)
	if err != nil {
		w.t.Fatalf("reading what Docker loaded: %v", err)
	}
	w.image = img
}

// sentName returns image as push and load name it, with the tag that they give a name without one,
// or nothing for a name they rightly refuse, failing the scenario if the command took it.
func (w *world) sentName(image string) string {
	w.t.Helper()
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		if w.err == nil {
			w.t.Fatalf("sent as %s, which isn't an image name: %v", image, err)
		}
		return ""
	}
	return reference.FamiliarString(reference.TagNameOnly(named))
}

// WhenIPrune prunes the build cache, the coordinator's if options name one, which sends nothing.
func (w *world) WhenIPrune(options ...option) {
	w.t.Helper()
	c := w.apply("prune", options)
	w.sendsNothing("WhenIPrune")
	w.run(append([]string{"prune"}, c.flags...)...)
}

// WhenIExport exports target to the folder target, in a folder of the command's own, unless options say where.
func (w *world) WhenIExport(target string, options ...option) {
	w.t.Helper()
	c := w.apply("export", options)
	dir := filepath.Join(w.newDest(), cmp.Or(c.name, target))
	w.sent = filesExported
	w.run(append([]string{"export", target, dir}, c.flags...)...)
	if w.err == nil {
		w.exported = dir
	}
}

// WhenIBuild builds target, and those that alongWith names, into the cache.
func (w *world) WhenIBuild(target string, options ...option) {
	w.t.Helper()
	c := w.apply("build", options)
	w.sendsNothing("WhenIBuild")
	args := append([]string{"build", target}, c.targets...)
	w.run(append(args, c.flags...)...)
}

// WhenIUpdate pins the pulls of the project to what their tags name now, with vamos update, all of them unless
// options name some.
func (w *world) WhenIUpdate(options ...option) {
	w.t.Helper()
	c := w.apply("update", options)
	w.sendsNothing("WhenIUpdate")
	w.run(append(append([]string{"update"}, c.targets...), c.flags...)...)
}

// dryRun gives --dry-run, so that vamos update writes nothing and fails if the lockfile would change.
// Update takes it.
func dryRun() option {
	return option{"dryRun", []string{"update"}, func(_ *world, c *commandLine) {
		c.flags = append(c.flags, "--dry-run")
	}}
}

// onlyThePulls names pulls for vamos update to pin, rather than every pull. Update takes it.
func onlyThePulls(pulls ...string) option {
	return option{"onlyThePulls", []string{"update"}, func(w *world, c *commandLine) {
		if len(pulls) == 0 {
			w.t.Fatal("onlyThePulls() names no pull")
		}
		c.targets = append(c.targets, pulls...)
	}}
}

// WhenIShowTheGraph shows the graph that target configures, which the scenario keeps, for Then steps that compare
// what other commands do with it, or forgets the one shown earlier if the command fails.
func (w *world) WhenIShowTheGraph(target string, options ...option) {
	w.t.Helper()
	w.graph, w.graphErr = nil, nil
	c := w.apply("graph", options)
	w.sendsNothing("WhenIShowTheGraph")
	w.run(append([]string{"graph", target}, c.flags...)...)
	if w.err != nil {
		w.graphErr = w.err
		return
	}
	g, err := graph.Decode([]byte(w.stdout))
	if err != nil {
		w.t.Fatalf("reading the graph: %v", err)
	}
	w.graph = g
}

// noGraph says why the scenario has no graph that WhenIShowTheGraph showed, for a step that needs one.
func (w *world) noGraph() string {
	if w.graphErr != nil {
		return fmt.Sprintf("no graph was shown, as the graph command failed: %v", w.graphErr)
	}
	return "no When step showed the graph"
}

// WhenIRun runs Vamos with args as they are, after -C, for a command line that the other When steps don't give:
// one that is itself a mistake, or that asks for help. A command line that builds is given by the When step of its
// command and the options that name its flags. It sends nothing that a later step can check.
func (w *world) WhenIRun(args ...string) {
	w.t.Helper()
	w.sendsNothing("WhenIRun")
	w.run(args...)
}

// WhenIRunVamosAlone runs Vamos without arguments, not even -C, so that no Given step may say where it runs.
func (w *world) WhenIRunVamosAlone() {
	w.t.Helper()
	if (w.dir != "" && w.dir != ".") || w.cDir != "" {
		w.t.Fatal("vamos alone runs in no directory that a Given step can give")
	}
	w.sendsNothing("WhenIRunVamosAlone")
	w.execute(w.project(), nil)
}

// sendsNothing records that the next command, run by step, sends nothing, so that nothing can be checked as unsent,
// failing the scenario if Given steps prepared a folder for it to send to.
func (w *world) sendsNothing(step string) {
	w.t.Helper()
	if w.prepared != "" {
		w.t.Fatalf("%s doesn't send to the folder that Given steps prepared", step)
	}
	w.dest, w.inProject, w.sent = "", false, ""
}

// newDest gives the next command a folder of its own to send to, so that checks see only what it sent,
// unless Given steps have put something in one for it.
func (w *world) newDest() string {
	w.dest, w.inProject = w.destination(), false
	w.prepared = ""
	return w.dest
}

// WhenAnAPIClientSendsTheGraphWithoutAWorkspaceName sends the graph that WhenIShowTheGraph showed, as an API client, or
// a client older than workspace names, would: in a graph request that names no workspace and asks for no empty tool
// caches, to a local executor on the scenario's stores, or, given onTheCoordinator, which alone of the options it
// takes, to that coordinator. The job's failure, if it fails, is the command's error; each status it reports of
// targets is a line of its standard output, "<nodes>: <status>", and what its steps print follows as they print it, so
// that their observations can be checked. It stops the scenario if no graph was shown, or the job can't be watched to
// its end.
func (w *world) WhenAnAPIClientSendsTheGraphWithoutAWorkspaceName(options ...option) {
	w.t.Helper()
	if w.graph == nil {
		w.t.Fatal(w.noGraph())
	}
	c := w.apply("build", options)
	coordinator := ""
	for i, flag := range c.flags {
		switch {
		case flag == "--coordinator" && i+1 < len(c.flags):
			coordinator = c.flags[i+1]
		case flag == "--coordinator", i > 0 && c.flags[i-1] == "--coordinator":
		default:
			w.t.Fatalf("WhenAnAPIClientSendsTheGraphWithoutAWorkspaceName takes onTheCoordinator alone, not %s", flag)
		}
	}
	w.stdout, w.stderr, w.err = "", "", nil
	var executor api.Executor
	var content interface {
		PutBytes(ctx context.Context, data []byte) (cache.Blob, error)
	}
	if coordinator != "" {
		client, err := vamosremote.NewClient(coordinator)
		if err != nil {
			w.t.Fatal(err)
		}
		defer client.Close()
		executor, content = client, client
	} else {
		local, err := run.NewLocal(w.stores.Options)
		if err != nil {
			w.t.Fatal(err)
		}
		defer local.Close()
		store, err := local.ContentStore()
		if err != nil {
			w.t.Fatal(err)
		}
		executor, content = local, store
	}
	ctx := w.t.Context()
	blob, err := content.PutBytes(ctx, graph.Encode(w.graph))
	if err != nil {
		w.t.Fatal(err)
	}
	platform, err := graph.ParsePlatform(w.graph.ExecPlatform)
	if err != nil {
		w.t.Fatal(err)
	}
	id, err := executor.Submit(ctx, api.Request{Graph: &api.GraphRequest{
		Graph: blob, Version: w.graph.Version, Platform: platform,
	}})
	if err != nil {
		w.err = err
		return
	}
	var stdout strings.Builder
	if err := executor.Watch(ctx, id, 0, func(e api.Event) error {
		switch e.Kind {
		case api.EventStatus:
			fmt.Fprintf(&stdout, "%v: %s\n", e.Nodes, e.Status)
		case api.EventOutput:
			stdout.Write(e.Data)
		}
		return nil
	}); err != nil {
		w.t.Fatalf("watching the job: %v", err)
	}
	w.stdout = stdout.String()
	outcome, err := executor.Result(ctx, id)
	if err != nil {
		w.t.Fatalf("reading the job's outcome: %v", err)
	}
	if outcome.Failure != nil {
		w.err = errors.New(outcome.Failure.Message)
	}
}
