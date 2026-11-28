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
		if err := delegateMemory(parent, root, pid); err != nil {
			t.Fatalf("delegating the memory controller from the worker's own cgroup: %v", err)
		}
		if procs := cgroupProcs(t, parent); len(procs) != 0 {
			t.Errorf("the worker's own cgroup still holds processes %v", procs)
		}
		if procs := cgroupProcs(t, filepath.Join(parent, leafCgroup)); !slices.Contains(procs, strconv.Itoa(pid)) {
			t.Errorf("the leaf holds processes %v; want %d, which was in the worker's own cgroup", procs, pid)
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
		err := delegateMemory(parent, root, os.Getpid())
		if !errors.Is(err, syscall.EBUSY) || !strings.Contains(err.Error(), parent+" holds processes") {
			t.Errorf("delegating the memory controller from a cgroup that isn't the worker's = %v; want EBUSY, "+
				"naming %s as holding processes", err, parent)
		}
		if procs := cgroupProcs(t, parent); !slices.Contains(procs, strconv.Itoa(pid)) {
			t.Errorf("the cgroup holds processes %v; want %d left in it", procs, pid)
		}
	})
	t.Run("The worker's own cgroup gives it once another worker has moved this one to the leaf", func(t *testing.T) {
		parent, root, other := cgroupHoldingAProcess(t, base.root, "moved")
		leaf := filepath.Join(parent, leafCgroup)
		testenv.Must(t, os.Mkdir(leaf, 0o755))
		pid := sleepIn(t, leaf)
		if err := delegateMemory(parent, root, pid); err != nil {
			t.Fatalf("delegating the memory controller from the worker's own cgroup: %v", err)
		}
		if procs := cgroupProcs(t, leaf); !slices.Contains(procs, strconv.Itoa(other)) {
			t.Errorf("the leaf holds processes %v; want %d, which was in the worker's own cgroup", procs, other)
		}
	})
	t.Run("Processes don't move into attempts' root when it is the leaf", func(t *testing.T) {
		parent, _, pid := cgroupHoldingAProcess(t, base.root, "collides")
		root := filepath.Join(parent, leafCgroup)
		testenv.Must(t, os.Mkdir(root, 0o755))
		err := delegateMemory(parent, root, pid)
		if !errors.Is(err, syscall.EBUSY) || !strings.Contains(err.Error(), "which is the leaf") {
			t.Errorf("delegating the memory controller to the leaf = %v; want EBUSY, naming the leaf", err)
		}
		if procs := cgroupProcs(t, parent); !slices.Contains(procs, strconv.Itoa(pid)) {
			t.Errorf("the cgroup holds processes %v; want %d left in it", procs, pid)
		}
	})
}

// TestMovingProcessesOutOfSight checks that a cgroup holding a process outside the worker's pid namespace, which
// cgroup.procs lists as 0, has none of its processes moved, as writing 0 would move the worker instead.
func TestMovingProcessesOutOfSight(t *testing.T) {
	from := t.TempDir() // a directory that acts as a cgroup
	testenv.Must(t, os.WriteFile(filepath.Join(from, "cgroup.procs"), []byte("123\n0\n"), 0o644))
	to := filepath.Join(from, leafCgroup)
	err := moveProcesses(from, to)
	if err == nil || !strings.Contains(err.Error(), "outside the worker's pid namespace") {
		t.Errorf("moving processes out of a cgroup with one out of sight = %v; want an error naming it", err)
	}
	if _, err := os.Stat(to); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leaf was made: %v", err)
	}
}

// cgroupHoldingAProcess makes the cgroup name beneath base, with a process sleeping in it, which stands for the
// worker's, and an empty cgroup beneath it for attempts' cgroups, and returns the two and the process's pid; the
// test's end kills the process and removes them.
func cgroupHoldingAProcess(t *testing.T, base, name string) (parent, root string, pid int) {
	t.Helper()
	parent = filepath.Join(base, name)
	root = filepath.Join(parent, "vamos")
	testenv.Must(t, os.Mkdir(parent, 0o755))
	t.Cleanup(func() {
		for _, d := range []string{root, filepath.Join(parent, leafCgroup), parent} {
			if err := os.Remove(d); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Logf("removing the cgroup %s: %v", d, err)
			}
		}
	})
	pid = sleepIn(t, parent) // killed before the cgroups are removed, as cleanups run last first
	testenv.Must(t, os.Mkdir(root, 0o755))
	return parent, root, pid
}

// sleepIn starts a process sleeping in the cgroup dir and returns its pid; the test's end kills it.
func sleepIn(t *testing.T, dir string) int {
	t.Helper()
	f, err := os.Open(dir)
	testenv.Must(t, err)
	defer f.Close()
	cmd := exec.Command("sleep", "600")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(f.Fd())}
	testenv.Must(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

// cgroupProcs returns the pids of the processes in the cgroup dir.
func cgroupProcs(t *testing.T, dir string) []string {
	t.Helper()
	procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	testenv.Must(t, err)
	return strings.Fields(string(procs))
}
