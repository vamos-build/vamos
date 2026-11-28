package worker

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/vamos-build/vamos/internal/testenv"
)

// TestDelegatingMemory checks that the memory controller reaches attempts' cgroups from a parent cgroup that holds
// processes, as a container's first process in a cgroup namespace of its own finds its cgroup, by moving them to a leaf
// beneath it, if it is the worker's own cgroup, and that the processes of one that isn't are left where they are,
// with an error that names it.
func TestDelegatingMemory(t *testing.T) {
	base, err := newContainment(testenv.CgroupRoot(t))
	if err != nil {
		testenv.Unavailable(t, "a cgroup of the test's own", err)
	}
	if base.noMemory != nil {
		testenv.Unavailable(t, "the memory controller in a cgroup of the test's own", base.noMemory)
	}
	t.Run("The worker's own cgroup gives it once its processes move to a leaf", func(t *testing.T) {
		parent, root, pid := cgroupHoldingAProcess(t, base.root, "own")
		if err := delegateMemory(parent, root, parent); err != nil {
			t.Fatalf("delegating the memory controller from the worker's own cgroup: %v", err)
		}
		if procs := cgroupProcs(t, parent); len(procs) != 0 {
			t.Errorf("the worker's own cgroup still holds processes %v", procs)
		}
		if procs := cgroupProcs(t, filepath.Join(parent, leafCgroup)); !slices.Contains(procs, pid) {
			t.Errorf("the leaf holds processes %v; want %s, which was in the worker's own cgroup", procs, pid)
		}
		c := &containment{root: root}
		f, err := c.create("counted")
		testenv.Must(t, err)
		f.Close()
		t.Cleanup(func() { _ = c.remove("counted") })
		if _, err := os.Stat(filepath.Join(c.path("counted"), "memory.current")); err != nil {
			t.Errorf("an attempt's cgroup doesn't count memory: %v", err)
		}
	})
	t.Run("Another cgroup's processes stay where they are", func(t *testing.T) {
		parent, root, pid := cgroupHoldingAProcess(t, base.root, "other")
		err := delegateMemory(parent, root, "/sys/fs/cgroup/elsewhere")
		if !errors.Is(err, syscall.EBUSY) || !strings.Contains(err.Error(), parent+" holds processes") {
			t.Errorf("delegating the memory controller from a cgroup that isn't the worker's = %v; want EBUSY, "+
				"naming %s as holding processes", err, parent)
		}
		if procs := cgroupProcs(t, parent); !slices.Contains(procs, pid) {
			t.Errorf("the cgroup holds processes %v; want %s left in it", procs, pid)
		}
	})
}

// cgroupHoldingAProcess makes the cgroup name beneath base, with a process sleeping in it and an empty cgroup beneath
// it for attempts' cgroups, and returns the two and the process's pid; the test's end kills the process and removes
// them.
func cgroupHoldingAProcess(t *testing.T, base, name string) (parent, root, pid string) {
	t.Helper()
	parent = filepath.Join(base, name)
	root = filepath.Join(parent, "vamos")
	testenv.Must(t, os.Mkdir(parent, 0o755))
	dir, err := os.Open(parent)
	testenv.Must(t, err)
	defer dir.Close()
	cmd := exec.Command("sleep", "600")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	testenv.Must(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		for _, d := range []string{root, filepath.Join(parent, leafCgroup), parent} {
			if err := os.Remove(d); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Logf("removing the cgroup %s: %v", d, err)
			}
		}
	})
	testenv.Must(t, os.Mkdir(root, 0o755))
	return parent, root, strconv.Itoa(cmd.Process.Pid)
}

// cgroupProcs returns the pids of the processes in the cgroup dir.
func cgroupProcs(t *testing.T, dir string) []string {
	t.Helper()
	procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	testenv.Must(t, err)
	return strings.Fields(string(procs))
}
