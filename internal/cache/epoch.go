package cache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrNoCacheEpoch is the error CacheEpoch wraps when it confirmed the generation but found or made no cache epoch
// for it: the epoch's directory is damaged, or it could not be read or made. Workers then give that generation's
// attempts empty caches, rather than failing them.
var ErrNoCacheEpoch = errors.New("no cache epoch")

// epochTries is how many times CacheEpoch starts over after a step failed with ENOENT while the generation stayed,
// before it gives up with ErrNoCacheEpoch, so that nothing loops a caller forever.
const epochTries = 5

// epochIDFile is the file in an epoch's directory that holds its ID.
const epochIDFile = "id"

// newCacheEpoch returns a new cache epoch: a random 128-bit ID in 32 lowercase hex digits.
func newCacheEpoch() string {
	var b [16]byte
	rand.Read(b[:]) // never fails: it crashes the program rather than return an error
	return hex.EncodeToString(b[:])
}

// ValidCacheEpoch reports whether epoch is a cache epoch as a record store makes one: 32 lowercase hex digits.
func ValidCacheEpoch(epoch string) bool {
	if len(epoch) != epochLen {
		return false
	}
	for _, c := range epoch {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// epochPrefix starts the name of each generation's epoch directory, epoch-<generation>, and of the temporary
// directories its creators fill, epoch-<generation>.tmp-<random>.
const epochPrefix = "epoch-"

// epochPath is where the epoch of generation is kept.
func (d *Directory) epochPath(generation uint64) string {
	return filepath.Join(d.dir, epochPrefix+strconv.FormatUint(generation, 10))
}

// errDamagedEpoch marks an epoch directory whose ID is empty or malformed, as a crash before its flush can leave it.
var errDamagedEpoch = errors.New("damaged")

// CacheEpoch returns the current generation and its cache epoch, made the first time any handle asks for it, in a
// directory named for the generation beside the file "generation", so that every handle, in this process or another,
// and every restart, agree on it, and a prune by any release, which moves the generation, gives a new one.
// An unreadable generation is returned as that error alone. With the generation confirmed but no epoch found or made,
// it returns the generation and an error wrapping ErrNoCacheEpoch; an epoch directory whose ID is missing or malformed
// is left as it is, and gives that error until the next prune, or until it is removed while no handle is open.
// It never fails a prune, which never asks for one.
func (d *Directory) CacheEpoch(ctx context.Context) (uint64, string, error) {
	tries := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		generation, err := d.Generation(ctx)
		if err != nil {
			return 0, "", err
		}
		dir := d.epochPath(generation)
		if err := d.epochStep("read", generation); err != nil {
			return 0, "", err
		}
		epoch, err := readEpoch(dir)
		made := false
		if errors.Is(err, errNoEpochDir) {
			epoch, made, err = d.makeEpoch(generation, dir)
		}
		// The epoch, found or made, counts only for the generation it was made for, which a prune may have moved
		// meanwhile, removing what this call found or made.
		confirmed, gerr := d.Generation(ctx)
		if gerr != nil {
			return 0, "", gerr
		}
		if confirmed != generation {
			if made {
				// Made for a generation a prune has passed, perhaps after the newer epoch's maker removed earlier
				// ones: nothing reads it again. If it stays, this handle cleans up again on its next call.
				if err := d.removeAll(dir); err != nil {
					d.warn(fmt.Errorf("removing an earlier cache epoch: %w", err))
					d.epochMu.Lock()
					d.staleLeft++
					d.epochMu.Unlock()
				}
			}
			continue
		}
		if errors.Is(err, fs.ErrNotExist) {
			if tries++; tries < epochTries {
				continue
			}
		}
		if err != nil {
			return generation, "", fmt.Errorf("%w for generation %d: %w", ErrNoCacheEpoch, generation, err)
		}
		if err := d.syncEpoch(generation, epoch); err != nil {
			return generation, "", fmt.Errorf("%w for generation %d: %w", ErrNoCacheEpoch, generation, err)
		}
		return generation, epoch, nil
	}
}

// errNoEpochDir says that a generation's epoch directory does not exist, so that CacheEpoch makes it.
var errNoEpochDir = errors.New("no epoch directory")

// readEpoch reads the ID in the epoch directory dir: errNoEpochDir if dir is missing, an error that matches
// fs.ErrNotExist if its ID file is, and one that matches errDamagedEpoch, naming dir, if the ID is empty or malformed.
// Only a regular file is read, and only as many bytes as an ID and one more, so that what a crash or a hand left there
// never blocks or floods the caller.
func readEpoch(dir string) (string, error) {
	damaged := func(holds string) error {
		return fmt.Errorf("the cache epoch directory %s is %w: its ID %s, not 32 lowercase hex digits; "+
			"stop the coordinator, remove the directory and start it again", dir, errDamagedEpoch, holds)
	}
	// The directory and its ID are opened without following a link, the ID within the directory opened and without
	// waiting for a writer, and checked once open, so that what is read is what was checked.
	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return "", errNoEpochDir
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return "", fmt.Errorf("the cache epoch directory %s is %w: it is not a directory; "+
			"stop the coordinator, remove it and start it again", dir, errDamagedEpoch)
	case err != nil:
		return "", fmt.Errorf("reading the cache epoch in %s: %w", dir, err)
	}
	defer unix.Close(dfd)
	fd, err := unix.Openat(dfd, epochIDFile, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return "", fmt.Errorf("reading the cache epoch in %s: %w", dir, fs.ErrNotExist)
	case errors.Is(err, unix.ELOOP):
		return "", damaged("is a symbolic link")
	case err != nil:
		return "", fmt.Errorf("reading the cache epoch in %s: %w", dir, err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(dir, epochIDFile))
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return "", fmt.Errorf("reading the cache epoch in %s: %w", dir, err)
	} else if !info.Mode().IsRegular() {
		return "", damaged("is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, epochLen+1))
	if err != nil {
		return "", fmt.Errorf("reading the cache epoch in %s: %w", dir, err)
	}
	epoch := string(data)
	switch {
	case epoch == "":
		return "", damaged("is empty")
	case !ValidCacheEpoch(epoch):
		return "", damaged(fmt.Sprintf("starts %q", epoch))
	}
	return epoch, nil
}

// epochLen is the length of a cache epoch.
const epochLen = 32

// makeEpoch makes the epoch directory dir for generation: a new ID, written into a temporary directory whose name
// carries the generation, flushed with it, and renamed into place, which fails onto a directory that already holds
// an ID, so that a handle that got there first keeps its own, which this one then reads. It reports whether this call
// made the epoch, and removes its temporary directory on every path.
func (d *Directory) makeEpoch(generation uint64, dir string) (epoch string, made bool, err error) {
	epoch = newCacheEpoch()
	tmp, err := os.MkdirTemp(d.dir, filepath.Base(dir)+".tmp-")
	if err != nil {
		return "", false, err
	}
	defer func() {
		if rerr := os.RemoveAll(tmp); rerr != nil && err == nil {
			d.warn(fmt.Errorf("removing %s: %w", tmp, rerr))
		}
	}()
	if err := d.epochStep("write", generation); err != nil {
		return "", false, err
	}
	if err := writeSynced(filepath.Join(tmp, epochIDFile), []byte(epoch)); err != nil {
		return "", false, err
	}
	if err := d.sync(tmp); err != nil {
		return "", false, err
	}
	if err := d.epochStep("rename", generation); err != nil {
		return "", false, err
	}
	err = os.Rename(tmp, dir)
	if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		epoch, err = readEpoch(dir)
		if errors.Is(err, errNoEpochDir) {
			err = fmt.Errorf("reading the cache epoch in %s: %w", dir, fs.ErrNotExist)
		}
		return epoch, false, err
	}
	if err != nil {
		return "", false, err
	}
	return epoch, true, nil
}

// syncEpoch flushes the record directory that holds the epoch's directory, unless this handle has already done so
// for epoch, so that an ID that any caller returns survives a crash; the first time it does, it removes what earlier
// generations left, whichever handle made the epoch, so that neither a failed flush nor a handle that recreated an
// earlier generation's directory before it saw the prune leaves anything behind for long.
func (d *Directory) syncEpoch(generation uint64, epoch string) error {
	d.epochMu.Lock()
	synced := d.syncedEpoch == epoch
	// A cleanup counts only if no earlier epoch was left since it listed the directory, by a call that made one
	// after the listing.
	cleaned, left := d.cleanedEpoch == epoch && d.cleanedLeft == d.staleLeft, d.staleLeft
	d.epochMu.Unlock()
	if !synced {
		if err := d.sync(d.dir); err != nil {
			return err
		}
		d.epochMu.Lock()
		d.syncedEpoch = epoch
		d.epochMu.Unlock()
	}
	if cleaned {
		return nil
	}
	// Cleaning up is tried again on each call until it succeeds, so that a brief failure leaves nothing for good,
	// but its failures are reported once for each epoch.
	d.epochMu.Lock()
	report := d.cleaningEpoch != epoch
	d.cleaningEpoch = epoch
	d.epochMu.Unlock()
	if d.removeEarlierEpochs(generation, report) {
		d.epochMu.Lock()
		d.cleanedEpoch, d.cleanedLeft = epoch, left
		d.epochMu.Unlock()
	}
	return nil
}

// removeEarlierEpochs removes the epoch directories and temporary directories of generations before generation,
// which nothing reads again, a crash's leftovers included, and never one of generation's own, which another handle
// may be about to rename. A removal that fails is left for a later call.
// It reports whether it removed them all, and reports failures only if report is set.
func (d *Directory) removeEarlierEpochs(generation uint64, report bool) bool {
	warn := func(err error) {
		if report {
			d.warn(err)
		}
	}
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		warn(fmt.Errorf("listing earlier cache epochs: %w", err))
		return false
	}
	removed := true
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), epochPrefix)
		if !ok {
			continue
		}
		number, _, _ := strings.Cut(rest, ".tmp-")
		g, err := strconv.ParseUint(number, 10, 64)
		if err != nil || g >= generation {
			continue
		}
		if err := d.removeAll(filepath.Join(d.dir, e.Name())); err != nil {
			warn(fmt.Errorf("removing an earlier cache epoch: %w", err))
			removed = false
		}
	}
	return removed
}

// writeSynced writes data to a new file at path and flushes it to disk.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// syncDir flushes the directory dir to disk, so that the entries renamed into it survive a crash.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// SetWarn makes warn receive what the directory can't do but carries on without, such as removing an earlier
// generation's cache epoch.
func (d *Directory) SetWarn(warn func(error)) {
	d.epochMu.Lock()
	defer d.epochMu.Unlock()
	d.warnFn = warn
}

// warn reports err to the handle's warn function, if it has one.
func (d *Directory) warn(err error) {
	d.epochMu.Lock()
	warn := d.warnFn
	d.epochMu.Unlock()
	if warn != nil {
		warn(err)
	}
}

// epochStep runs the test hook for the step of making generation's epoch, if there is one.
func (d *Directory) epochStep(step string, generation uint64) error {
	if d.epochHook == nil {
		return nil
	}
	return d.epochHook(step, generation)
}

// CacheEpoch returns the current generation and its cache epoch, made the first time it is asked for, and forgotten
// as ClearResults advances the generation.
func (m *Memory) CacheEpoch(context.Context) (uint64, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.epoch == "" {
		m.epoch = newCacheEpoch()
	}
	return m.cleared, m.epoch, nil
}
