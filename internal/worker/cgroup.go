package worker

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vamos-build/vamos/internal/remote"
)

// cgroupRoot is where the worker makes a cgroup for each attempt, beneath the cgroup v2 hierarchy,
// so that a kill reaches every process an attempt started, however it detached itself.
const cgroupRoot = "/sys/fs/cgroup/vamos"

// containment is how attempts are contained: cgroups, when the host has cgroup v2 that the worker may write.
type containment struct {
	root string // the cgroup that attempts' cgroups are made in
	// noMemory is why attempts' cgroups can't count their peak memory, if they can't: the memory controller couldn't
	// be enabled for them. A kernel without memory.peak, before Linux 5.19, leaves it nil but counts no peak either.
	noMemory error
}

// newContainment checks that attempts can be contained here, making the worker's cgroup, and returns how.
// A worker that can't contain attempts mustn't register: a kill that misses a process leaves it running.
func newContainment(root string) (*containment, error) {
	root = filepath.Clean(root)
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "cgroup.controllers")); err != nil {
		return nil, fmt.Errorf("attempts can't be contained: the cgroup v2 hierarchy isn't at %s: %w",
			filepath.Dir(root), err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("attempts can't be contained: making the cgroup %s: %w", root, err)
	}
	// A cgroup can hold processes only if it has no children with controllers, or controllers of its own:
	// the worker's cgroup holds none; each attempt's cgroup holds that attempt.
	probe := filepath.Join(root, "probe")
	if err := os.Mkdir(probe, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("attempts can't be contained: making a cgroup in %s: %w", root, err)
	}
	if _, err := os.Stat(filepath.Join(probe, "cgroup.kill")); err != nil {
		os.Remove(probe)
		return nil, fmt.Errorf("attempts can't be contained: the kernel's cgroups have no cgroup.kill: %w", err)
	}
	if err := os.Remove(probe); err != nil {
		return nil, fmt.Errorf("attempts can't be contained: removing a cgroup in %s: %w", root, err)
	}
	// Attempts' cgroups count their peak memory only if the memory controller reaches them and the kernel has
	// memory.peak; without either, their reports leave the peak out.
	c := &containment{root: root}
	c.noMemory = delegateMemory(filepath.Dir(root), root, os.Getpid()) // the worker contains attempts all the same
	return c, nil
}

// leafCgroup is the cgroup, beneath the worker's own, that delegateMemory moves the processes of the worker's own
// cgroup to, as the Docker-in-Docker entrypoint does.
const leafCgroup = "init"

// delegateMemory enables the memory controller in root, the cgroup attempts' cgroups are made in, for them, and so
// first in parent, root's parent, for root. A cgroup that holds processes can't give its children controllers, unless
// it is the hierarchy's root, so if parent holds them and is the worker's own cgroup, the one that holds pid, the
// worker's process, or whose leaf does, as when the worker is a container's first process in a cgroup namespace of its
// own, its processes move to a leaf beneath it; the processes of a cgroup that isn't the worker's are left where they
// are. It returns why the controller can't reach root's children, or nil.
func delegateMemory(parent, root string, pid int) error {
	if controllers, err := os.ReadFile(filepath.Join(root, "cgroup.controllers")); err == nil &&
		slices.Contains(strings.Fields(string(controllers)), "memory") {
		return enableMemory(root)
	}
	controllers, err := os.ReadFile(filepath.Join(parent, "cgroup.controllers"))
	if err != nil {
		return fmt.Errorf("reading the controllers of %s: %w", parent, err)
	}
	if !slices.Contains(strings.Fields(string(controllers)), "memory") {
		return fmt.Errorf("%s wasn't given the memory controller: its cgroup.controllers lists %q, which whatever "+
			"made it, such as the container runtime, must give it", parent, strings.TrimSpace(string(controllers)))
	}
	err = enableMemory(parent)
	if err == nil {
		return enableMemory(root)
	}
	if !errors.Is(err, syscall.EBUSY) {
		return err
	}
	leaf := filepath.Join(parent, leafCgroup)
	if leaf == root {
		return fmt.Errorf("%s holds processes, so it can't give the memory controller to %s, which is the leaf, %s, "+
			"that the worker would move them to: %w", parent, root, leafCgroup, err)
	}
	// The worker's own cgroup is found by its membership, as /proc/self/cgroup's path is relative to a cgroup
	// namespace's root, which needn't be where the hierarchy is mounted; a worker that another, starting in the same
	// cgroup at once, has moved already is in the leaf.
	if own, rerr := cgroupHolds(parent, pid); rerr != nil {
		return rerr
	} else if !own {
		if own, rerr = cgroupHolds(leaf, pid); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		} else if !own {
			return fmt.Errorf("%s holds processes, so it can't give the memory controller to %s, and isn't the "+
				"worker's own cgroup, whose processes the worker would move out of it: %w", parent, root, err)
		}
	}
	// A process that a process in parent forks while its processes move lands in parent, so the move is tried again.
	for tries := 1; ; tries++ {
		if err := moveProcesses(parent, leaf); err != nil {
			return err
		}
		err = enableMemory(parent)
		if err == nil {
			return enableMemory(root)
		}
		if !errors.Is(err, syscall.EBUSY) {
			return err
		}
		if tries == 4 {
			return fmt.Errorf("%s still holds processes after moving them to %s %d times: %w", parent, leaf, tries, err)
		}
	}
}

// cgroupHolds reports whether the cgroup dir holds the process pid.
func cgroupHolds(dir string, pid int) (bool, error) {
	procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return false, fmt.Errorf("reading the processes of %s: %w", dir, err)
	}
	return slices.Contains(strings.Fields(string(procs)), strconv.Itoa(pid)), nil
}

// enableMemory enables the memory controller for dir's children, in its cgroup.subtree_control.
func enableMemory(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte("+memory"), 0o644); err != nil {
		return fmt.Errorf("enabling the memory controller for the cgroups beneath %s: %w", dir, err)
	}
	return nil
}

// moveProcesses moves every process in the cgroup from to the cgroup to, making it; a process that exits before it
// is moved is no longer there to move.
func moveProcesses(from, to string) error {
	procs, err := os.ReadFile(filepath.Join(from, "cgroup.procs"))
	if err != nil {
		return fmt.Errorf("reading the processes of %s: %w", from, err)
	}
	// The kernel lists a process outside the worker's pid namespace as 0, which, written, would move the worker
	// instead; such a process can't be moved and would keep processes in from, so none are moved.
	if slices.Contains(strings.Fields(string(procs)), "0") {
		return fmt.Errorf("%s holds processes outside the worker's pid namespace, which it can't move to %s",
			from, to)
	}
	if err := os.Mkdir(to, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("making the cgroup %s to move the processes of %s to: %w", to, from, err)
	}
	for pid := range strings.FieldsSeq(string(procs)) {
		err := os.WriteFile(filepath.Join(to, "cgroup.procs"), []byte(pid), 0o644)
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("moving process %s from %s to %s: %w", pid, from, to, err)
		}
	}
	return nil
}

// path returns the cgroup of the attempt id.
func (c *containment) path(id string) string {
	return filepath.Join(c.root, "attempt-"+id)
}

// create makes the cgroup for the attempt id and returns it, open, for the attempt's process to be started in.
// The caller closes the file.
func (c *containment) create(id string) (*os.File, error) {
	dir := c.path(id)
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("making the attempt's cgroup: %w", err)
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("opening the attempt's cgroup: %w", err)
	}
	return f, nil
}

// usage returns what the attempt id's processes have used, as its cgroup counts it: its CPU time, always counted, and
// its peak memory, if the memory controller reaches it; nil if the cgroup can tell nothing.
func (c *containment) usage(id string) *remote.Usage {
	var u remote.Usage
	if stat, err := os.ReadFile(filepath.Join(c.path(id), "cpu.stat")); err == nil {
		for line := range strings.SplitSeq(string(stat), "\n") {
			if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
				if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n >= 0 {
					u.CPUMicros = &n
				}
			}
		}
	}
	if peak, err := os.ReadFile(filepath.Join(c.path(id), "memory.peak")); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(string(peak)), 10, 64); err == nil && n >= 0 {
			u.MemoryPeak = &n
		}
	}
	if u.CPUMicros == nil && u.MemoryPeak == nil {
		return nil
	}
	return &u
}

// errStuck says that an attempt's processes didn't exit once killed.
var errStuck = errors.New("the attempt's processes didn't exit")

// kill kills every process in the attempt's cgroup and waits for it to empty, for at most wait,
// then removes the cgroup.
func (c *containment) kill(id string, wait time.Duration) error {
	if err := c.stop(id, wait); err != nil {
		return err
	}
	return c.remove(id)
}

// holds reports whether the attempt's cgroup holds the process pid, which it does until the process has exited,
// zombie or not, and never once its pid is another's, which another cgroup holds; a cgroup that is there but can't
// be read is taken to hold it, as the process hasn't been waited for, and one that is gone holds nothing.
func (c *containment) holds(id string, pid int) bool {
	held, err := cgroupHolds(c.path(id), pid)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	return held
}

// stop kills every process in the attempt's cgroup and waits for it to empty, for at most wait, leaving the cgroup,
// so that what its processes used can still be read.
func (c *containment) stop(id string, wait time.Duration) error {
	dir := c.path(id)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0o644); err != nil {
		return fmt.Errorf("killing the attempt's cgroup: %w", err)
	}
	deadline := time.Now().Add(wait)
	for {
		procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			return fmt.Errorf("reading the attempt's cgroup: %w", err)
		}
		if strings.TrimSpace(string(procs)) == "" {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w within %s of being killed: %s", errStuck, wait,
				strings.Join(strings.Fields(string(procs)), ", "))
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

// remove removes the attempt's cgroup, which must be empty.
func (c *containment) remove(id string) error {
	if err := os.Remove(c.path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing the attempt's cgroup: %w", err)
	}
	return nil
}

// leftovers returns the IDs of the attempts whose cgroups remain from an earlier run of a worker that crashed.
func (c *containment) leftovers() ([]string, error) {
	entries, err := os.ReadDir(c.root)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if id, ok := strings.CutPrefix(e.Name(), "attempt-"); ok && e.IsDir() {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// killTree kills every process in the attempt's cgroup and those beneath it, without waiting; a cgroup that is gone
// holds none.
func (c *containment) killTree(id string) error {
	err := os.WriteFile(filepath.Join(c.path(id), "cgroup.kill"), []byte("1"), 0o644)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// populated reports whether the attempt's cgroup, or any beneath it, holds a process, as its cgroup.events says; a
// cgroup that is gone holds none.
func (c *containment) populated(id string) (bool, error) {
	events, err := os.ReadFile(filepath.Join(c.path(id), "cgroup.events"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(string(events), "\n") {
		if v, ok := strings.CutPrefix(line, "populated "); ok {
			return strings.TrimSpace(v) != "0", nil
		}
	}
	return false, fmt.Errorf("the cgroup of attempt %s says nothing of whether it is populated", id)
}

// removeTree removes the attempt's cgroup and every cgroup beneath it, from the bottom up, which must be empty, and
// returns nil only once the attempt's cgroup is gone; one that is gone is removed already, and a cgroup beneath it
// that goes as the tree is walked is passed over.
func (c *containment) removeTree(id string) error {
	top := c.path(id)
	var dirs []string
	err := filepath.WalkDir(top, func(path string, e os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if e.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, dir := range slices.Backward(dirs) {
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing the cgroup %s: %w", dir, err)
		}
	}
	if _, err := os.Lstat(top); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the cgroup %s is still there: %w", top, cmp.Or(err, error(syscall.EBUSY)))
	}
	return nil
}
