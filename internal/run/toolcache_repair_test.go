package run

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vamos-build/vamos/internal/cache"
	"github.com/vamos-build/vamos/internal/graph"
	"github.com/vamos-build/vamos/internal/sched"
	"github.com/vamos-build/vamos/internal/testenv"

	"go.podman.io/buildah/define"
	"golang.org/x/sys/unix"
)

// TestAttemptToolCacheRoot checks that an attempt keeps the workspace's caches under the root its worker chose only
// for a request whose workspace name is valid, and gives every cache empty, failing nothing, to one whose name is
// empty or malformed, as to a push or an attempt whose worker chose no root.
func TestAttemptToolCacheRoot(t *testing.T) {
	const root = "/var/lib/containers/vamos/worker-tool-caches/r/e"
	for _, tc := range []struct {
		name      string
		root      string
		request   *sched.Request
		wantRoot  string
		wantEmpty bool
	}{
		{name: "a valid name", root: root, request: &sched.Request{Workspace: "com.acme.shop"}, wantRoot: root},
		{name: "an empty name", root: root, request: &sched.Request{}, wantEmpty: true},
		{name: "a malformed name", root: root, request: &sched.Request{Workspace: "../x"}, wantEmpty: true},
		{name: "no root", request: &sched.Request{Workspace: "com.acme.shop"}, wantEmpty: true},
		{name: "a push", root: root, wantEmpty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := attemptToolCacheRoot(AttemptInput{ToolCacheRoot: tc.root, Request: tc.request})
			if got != tc.wantRoot || (got == "") != tc.wantEmpty {
				t.Errorf("attemptToolCacheRoot = %q; want %q", got, tc.wantRoot)
			}
		})
	}
}

// TestRepairRefusedGivesEmpty checks that a cache whose data is missing, and whose repair fails, as with EINVAL or
// ENOSYS where renameat2's flag isn't supported, or a leaf that can't be written, is given empty, recorded with no
// environment, the refusal logged with its errno, while the attempt's other mount stays warm, and no temporary
// directory is left.
func TestRepairRefusedGivesEmpty(t *testing.T) {
	for _, tc := range []struct {
		errno   syscall.Errno
		prepare bool // the repair's temporary directory can't be made, rather than its rename refused
	}{
		{errno: unix.EINVAL},
		{errno: unix.ENOSYS},
		{errno: unix.EROFS, prepare: true},
	} {
		errno := tc.errno
		t.Run(errno.Error(), func(t *testing.T) {
			st := cacheTarget(t)
			log, err := cache.NewLog()
			testenv.Must(t, err)
			t.Cleanup(log.Discard)
			st.log = log
			var output strings.Builder
			st.events = sched.OutputFunc(func(stream byte, data []byte) {
				if stream == cache.StreamStderr {
					output.Write(data)
				}
			})
			var logged []string
			r := &localRunner{store: st.runner.store, isolation: define.IsolationChroot, toolCacheRoot: t.TempDir(),
				logf: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }}
			st.runner = r
			uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
			caches := []graph.ToolCache{
				{Path: "/warm", Label: "//:warm", Owner: uid, Group: gid},
				{Path: "/broken", Label: "//:broken", Owner: uid, Group: gid},
			}
			envs := map[string]string{"//:warm": "scratch/linux/amd64", "//:broken": "scratch/linux/amd64"}
			mapping := idMappingName(st.builder.IDMappingOptions)
			// Both caches exist, the warm one holding a marker; the broken one has lost its data, as a delete
			// stopped by a kill leaves it.
			var dirs []string
			for _, c := range caches {
				m := &toolCacheMount{ToolCache: c, environment: envs[c.Label], hostUID: uid, hostGID: gid}
				dir, err := persistentToolCache(r.toolCacheRoot, "com.acme.shop", m, mapping)
				testenv.Must(t, err)
				dirs = append(dirs, dir)
			}
			testenv.Must(t, os.WriteFile(filepath.Join(dirs[0], "marker"), nil, 0o644))
			testenv.Must(t, os.Remove(dirs[1]))
			if tc.prepare {
				original := makeTempDir
				makeTempDir = func(string, string) (string, error) { return "", errno }
				t.Cleanup(func() { makeTempDir = original })
			} else {
				renameNoReplace = func(string, string) error { return errno }
			}
			t.Cleanup(func() {
				renameNoReplace = func(from, to string) error {
					return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
				}
			})
			req := sched.Request{Action: &sched.Action{Kind: sched.KindTask, ToolCaches: caches},
				Workspace: "com.acme.shop", CacheEnvironments: envs}
			testenv.Must(t, r.openToolCaches(st, req))
			warm, broken := st.caches.mounts[0], st.caches.mounts[1]
			if warm.empty || warm.dir != dirs[0] || warm.environment == "" {
				t.Errorf("the warm mount is %s, empty %v, environment %q; want the workspace's %s", warm.dir,
					warm.empty, warm.environment, dirs[0])
			}
			if !broken.empty || broken.environment != "" || strings.HasPrefix(broken.dir, r.toolCacheRoot) {
				t.Errorf("the broken mount is %s, empty %v, environment %q; want an empty one of the attempt's own",
					broken.dir, broken.empty, broken.environment)
			}
			if !strings.Contains(output.String(), "vamos: warning: tool cache //:broken") {
				t.Errorf("the target's output says %q; want the warning that //:broken is given empty", output.String())
			}
			// It is recorded with the steps' output, so that a replay says it too.
			store := cache.NewMemory()
			blob, err := log.Save(t.Context(), store)
			testenv.Must(t, err)
			saved, err := store.Get(t.Context(), *blob)
			testenv.Must(t, err)
			defer saved.Close()
			var replayed strings.Builder
			testenv.Must(t, cache.ReplayLog(t.Context(), saved, io.Discard, &replayed))
			if !strings.Contains(replayed.String(), "vamos: warning: tool cache //:broken") {
				t.Errorf("the recorded log replays %q; want the warning", replayed.String())
			}
			if len(logged) != 1 || !strings.Contains(logged[0], "//:broken") ||
				!strings.Contains(logged[0], errno.Error()) {
				t.Errorf("logged %q; want the refusal of //:broken with %q", logged, errno.Error())
			}
			entries, err := os.ReadDir(filepath.Dir(dirs[1]))
			testenv.Must(t, err)
			if len(entries) != 0 {
				t.Errorf("the broken cache's directory holds %v; want nothing left", entries)
			}
		})
	}
}

// repairRoleEnv names the role of a test binary run as one of TestRepairRace's repairing processes, and
// repairDirEnv the directory the two meet in.
const (
	repairRoleEnv = "VAMOS_TEST_REPAIR_ROLE"
	repairDirEnv  = "VAMOS_TEST_REPAIR_DIR"
)

// TestRepairRace checks that two attempts, in separate processes, that both find a cache's data missing end with one
// data directory: the second's rename doesn't replace the first's, though the first's is empty and held open, so that
// a marker the first writes through it is seen in the cache, and both see one inode.
func TestRepairRace(t *testing.T) {
	if os.Getenv(repairRoleEnv) != "" {
		t.Skip("run as a repairing process")
	}
	meet := t.TempDir()
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	m := &toolCacheMount{Path: "/cache", Label: "//:tool", Owner: uid, Group: gid,
		environment: "scratch/linux/amd64", hostUID: uid, hostGID: gid}
	data, err := persistentToolCache(filepath.Join(meet, "root"), "com.acme.shop", m, "")
	testenv.Must(t, err)
	testenv.Must(t, os.Remove(data))
	exe, err := os.Executable()
	testenv.Must(t, err)
	start := func(role string) (*exec.Cmd, *strings.Builder) {
		cmd := exec.Command(exe, "-test.run=^TestRepairProcess$")
		cmd.Env = append(os.Environ(), repairRoleEnv+"="+role, repairDirEnv+"="+meet)
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		testenv.Must(t, cmd.Start())
		return cmd, &out
	}
	first, firstOut := start("first")
	second, secondOut := start("second")
	for _, p := range []struct {
		cmd *exec.Cmd
		out *strings.Builder
	}{{first, firstOut}, {second, secondOut}} {
		if err := p.cmd.Wait(); err != nil {
			t.Fatalf("a repairing process failed: %v\n%s", err, p.out)
		}
	}
	inode := func(out string) string {
		_, after, _ := strings.Cut(out, "inode=")
		return strings.Fields(after + " ")[0]
	}
	if a, b := inode(firstOut.String()), inode(secondOut.String()); a == "" || a != b {
		t.Errorf("the processes ended with data of inodes %q and %q; want one", a, b)
	}
	if _, err := os.Stat(filepath.Join(data, "marker")); err != nil {
		t.Errorf("the marker the first wrote through its open data isn't in the cache: %v", err)
	}
}

// TestRepairProcess is one of TestRepairRace's repairing processes, run as the test binary; it skips otherwise.
// The second finds the data missing first and waits; the first repairs it and holds it open; the second then renames
// its own, and the first writes a marker through the directory it held.
func TestRepairProcess(t *testing.T) {
	role, meet := os.Getenv(repairRoleEnv), os.Getenv(repairDirEnv)
	if role == "" {
		t.Skip("run by TestRepairRace")
	}
	signal := func(name string) { testenv.Must(t, os.WriteFile(filepath.Join(meet, name), nil, 0o600)) }
	await := func(name string) {
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(meet, name)); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s waited for %s", role, name)
			}
		}
	}
	switch role {
	case "first":
		repairHook = func() { await("second-ready") }
	case "second":
		repairHook = func() {
			signal("second-ready")
			await("first-open")
		}
	}
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	m := &toolCacheMount{Path: "/cache", Label: "//:tool", Owner: uid, Group: gid,
		environment: "scratch/linux/amd64", hostUID: uid, hostGID: gid}
	data, err := persistentToolCache(filepath.Join(meet, "root"), "com.acme.shop", m, "")
	testenv.Must(t, err)
	dir, err := os.Open(data)
	testenv.Must(t, err)
	defer dir.Close()
	var st unix.Stat_t
	testenv.Must(t, unix.Fstat(int(dir.Fd()), &st))
	fmt.Printf("inode=%s\n", strconv.FormatUint(st.Ino, 10))
	switch role {
	case "first":
		signal("first-open")
		await("second-done")
		fd, err := unix.Openat(int(dir.Fd()), "marker", unix.O_CREAT|unix.O_WRONLY, 0o644)
		testenv.Must(t, err)
		testenv.Must(t, unix.Close(fd))
	case "second":
		signal("second-done")
	}
}
