package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
)

// Directory is a content store and record store in a directory on disk: the local implementation of both,
// which the local executor keeps beside its container store.
// Independent writes publish complete files, including across processes;
// they do not deduplicate work or transact across records.
// An open Directory holds the directory's advisory lock shared, and Prune takes it exclusive,
// so that a prune and any other use exclude each other, across processes as within one;
// the unit of protection is the open handle, which Close releases.
// Both take the lock without waiting: a prune that meets an open handle, and an open that meets a prune,
// each fail with ErrLocked, naming the other.
type Directory struct {
	dir  string // holds cas/sha256/<hex>, ac/<hex>, tags/<hex>, history/<hex>, tmp/ and the lock file
	lock *dirLock

	// history serializes this handle's history adds and prunes, before the history lock file does across handles
	// and processes; a channel rather than a mutex, so that waiting for it can end.
	history     chan struct{}
	historyWait time.Duration      // how long an add or prune waits for the history lock, in all
	remove      func(string) error // removes a history record; tests replace it
	sizes       *sizes             // what the files hold, counted as they change

	// epochMu guards the epochs and counts below, and warnFn.
	epochMu       sync.Mutex
	syncedEpoch   string      // the cache epoch this handle last flushed the directory for
	cleanedEpoch  string      // the cache epoch for which this handle last removed earlier ones, all of them
	cleaningEpoch string      // the cache epoch for which this handle last tried to, whose failures it reported
	cleanedLeft   uint64      // staleLeft as the cleanup of cleanedEpoch listed the directory
	staleLeft     uint64      // counts the earlier epochs this handle made and failed to remove
	warnFn        func(error) // receives what CacheEpoch carries on without; nil drops it
	// epochHook, if set, runs before CacheEpoch reads a generation's epoch, "read", and before each step of making
	// it, "write" and "rename", and fails the step with what it returns; tests set it to pause or fail a step.
	epochHook func(step string, generation uint64) error
	sync      func(dir string) error // flushes a directory; tests replace it
	removeAll func(string) error     // removes an earlier generation's epoch directory; tests replace it
}

var (
	_ ContentStore = (*Directory)(nil)
	_ RecordStore  = (*Directory)(nil)
)

// subdirectories are the directories a Directory holds.
var subdirectories = []string{"cas/sha256", "ac", "tags", "history", "tmp"}

// OpenDirectory opens the stores in dir, creating it if need be, and holds its lock shared until Close.
// It fails with ErrLocked while a prune holds the directory.
func OpenDirectory(dir string) (*Directory, error) {
	if err := makeSubdirectories(dir); err != nil {
		return nil, fmt.Errorf("opening build cache: %w", err)
	}
	lock, err := lockShared(dir)
	if err != nil {
		return nil, fmt.Errorf("opening build cache: %w", err)
	}
	return &Directory{
		dir:         dir,
		lock:        lock,
		history:     make(chan struct{}, 1),
		historyWait: historyLockWait,
		remove:      os.Remove,
		sizes:       newSizes(dir),
		sync:        syncDir,
		removeAll:   os.RemoveAll,
	}, nil
}

// Size returns how many bytes the directory's blobs and records hold, and whether the count is whole. The first call
// starts it: a walk of what is there, in the background, before whose end the count is partial, and what is written
// and removed through the directory since. What another process, or a hand, changes in it isn't counted.
func (d *Directory) Size() (DirectorySize, bool) {
	return d.sizes.size()
}

// commit finishes f and moves it to path, replacing whatever is there, counting the difference it makes to what the
// directory holds. It is closed first, as a close may flush what was written, so that the count, which each counted
// write holds in turn, is held only for the rename and the reads of the file's size around it.
func (d *Directory) commit(f *pendingFile, path string) error {
	if err := f.f.Close(); err != nil {
		return err
	}
	return d.sizes.change(path, func() error { return os.Rename(f.f.Name(), path) })
}

// Close releases the directory's lock.
// The stores can't be used afterwards.
func (d *Directory) Close() error {
	d.sizes.close()
	return d.lock.release()
}

// Prune removes every blob and action result, but no tag record, holding the directory's lock exclusive meanwhile,
// and returns how many results and blobs there were.
// first, if not nil, runs once the lock is held and before anything is removed, for what the caller removes
// under the same exclusion, such as the images the results name; its failure is reported with the prune's,
// which goes ahead.
// It fails with ErrLocked, removing nothing and without calling first, if another handle holds the directory,
// in this process or another; and with ErrRelock, which never matches ErrLocked, whenever it leaves the directory
// without its shared lock, after a refused upgrade or after pruning, which its caller checks for first.
func (d *Directory) Prune(ctx context.Context, first func() error) (results, blobs int, err error) {
	shared, err := d.lock.exclusive(d.dir)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if serr := shared(); serr != nil {
			err = errors.Join(err, serr)
		}
	}()
	var errs []error
	if first != nil {
		if err := first(); err != nil {
			errs = append(errs, err)
		}
	}
	if results, err = d.ClearResults(ctx); err != nil {
		return results, 0, errors.Join(append(errs, err)...)
	}
	blobs, err = d.ClearContent(ctx)
	return results, blobs, errors.Join(append(errs, err)...)
}

// makeSubdirectories makes the directories a Directory holds within dir.
func makeSubdirectories(dir string) error {
	for _, sub := range subdirectories {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// blobPath returns where the blob b, which must be valid, is kept.
func (d *Directory) blobPath(b Blob) string {
	return filepath.Join(d.dir, "cas", b.Digest.Algorithm().String(), b.Digest.Encoded())
}

// pendingFile is a file being written into the directory.
// It is written to a temporary file and renamed into place once complete,
// so that it is never seen partly written, even by another Vamos process.
// Its digest and size are worked out as it is written.
type pendingFile struct {
	f        *os.File
	digester digest.Digester
	size     int64
}

// create starts writing a file into the directory.
// The caller commits or discards it.
func (d *Directory) create() (*pendingFile, error) {
	f, err := os.CreateTemp(filepath.Join(d.dir, "tmp"), "pending-")
	if err != nil {
		return nil, err
	}
	return &pendingFile{f: f, digester: digest.Canonical.Digester()}, nil
}

// Write appends data to the file.
func (p *pendingFile) Write(data []byte) (int, error) {
	n, err := p.f.Write(data)
	p.digester.Hash().Write(data[:n])
	p.size += int64(n)
	return n, err
}

// blob returns the blob that what has been written so far makes.
func (p *pendingFile) blob() Blob {
	return Blob{Digest: p.digester.Digest(), Size: p.size}
}

// discard removes the file, unless it has been committed.
func (p *pendingFile) discard() {
	p.f.Close()
	os.Remove(p.f.Name()) // fails harmlessly once committed
}

// Has reports whether the directory holds b: a file of its size under its digest.
func (d *Directory) Has(_ context.Context, b Blob) error {
	if err := b.Validate(); err != nil {
		return err
	}
	info, err := os.Stat(d.blobPath(b))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return missing(b)
	case err != nil:
		return err
	case info.Size() != b.Size:
		return Corrupt(b, fmt.Sprintf("it holds %d bytes, not %d", info.Size(), b.Size))
	}
	return nil
}

// Missing returns which of blobs the directory lacks or holds corrupt.
func (d *Directory) Missing(ctx context.Context, blobs []Blob) ([]Blob, error) {
	return missingOf(ctx, d, blobs)
}

// Put stores what r holds as a blob, or fails with ErrOverLimit, storing nothing, if it holds more than limit bytes.
func (d *Directory) Put(_ context.Context, r io.Reader, limit int64) (Blob, error) {
	f, err := d.create()
	if err != nil {
		return Blob{}, err
	}
	defer f.discard()
	if _, err := io.Copy(f, limited(r, limit)); err != nil {
		return Blob{}, err
	}
	b := f.blob()
	if b.Size > limit {
		return Blob{}, fmt.Errorf("%w: %d", ErrOverLimit, limit)
	}
	// The same digest means the same content, so replacing an existing blob changes nothing, unless it was corrupt.
	return b, d.commit(f, d.blobPath(b))
}

// PutBytes stores data as a blob.
func (d *Directory) PutBytes(ctx context.Context, data []byte) (Blob, error) {
	return d.Put(ctx, bytes.NewReader(data), int64(len(data)))
}

// Import stores what r holds as b, failing with ErrCorrupt, and storing nothing, if it isn't b's content.
func (d *Directory) Import(_ context.Context, b Blob, r io.Reader) error {
	if err := b.Validate(); err != nil {
		return err
	}
	f, err := d.create()
	if err != nil {
		return err
	}
	defer f.discard()
	if _, err := io.Copy(f, limited(r, b.Size)); err != nil {
		return err
	}
	if got := f.blob(); got != b {
		return Corrupt(b, fmt.Sprintf("the bytes imported make blob %s of %d bytes", got.Digest, got.Size))
	}
	return d.commit(f, d.blobPath(b))
}

// Get opens b for reading, as a stream that verifies it.
func (d *Directory) Get(_ context.Context, b Blob) (io.ReadCloser, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	f, err := os.Open(d.blobPath(b))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, missing(b)
	} else if err != nil {
		return nil, err
	}
	return verify(f, b, func() { d.drop(b, f) }), nil
}

// drop removes the blob b, which f, open, was found to hold corrupt,
// unless the file under b's digest has been replaced since, as a put that repairs it does.
// A failure leaves the blob for a later read to find corrupt again.
func (d *Directory) drop(b Blob, f *os.File) {
	path := d.blobPath(b)
	opened, err := f.Stat()
	if err != nil {
		return
	}
	_ = d.sizes.change(path, func() error {
		if current, err := os.Stat(path); err == nil && os.SameFile(opened, current) {
			return os.Remove(path)
		}
		return nil
	})
}

// Read returns b's content, verified, if it is at most limit bytes.
func (d *Directory) Read(ctx context.Context, b Blob, limit int64) ([]byte, error) {
	return readAll(ctx, d, b, limit)
}

// Stat returns the blob held under d, by its file's size.
func (d *Directory) Stat(_ context.Context, dg digest.Digest) (Blob, error) {
	b := Blob{Digest: dg}
	if err := b.Validate(); err != nil {
		return Blob{}, err
	}
	info, err := os.Stat(d.blobPath(b))
	if errors.Is(err, fs.ErrNotExist) {
		return Blob{}, missing(b)
	} else if err != nil {
		return Blob{}, err
	}
	b.Size = info.Size()
	return b, nil
}

// ReadMany returns the content of each of blobs, verified.
func (d *Directory) ReadMany(ctx context.Context, blobs []Blob, limit int64) ([][]byte, error) {
	return readMany(ctx, d, blobs, limit)
}

// ClearContent removes every blob, and pending files, returning how many blobs there were.
// A writer in another process that is publishing meanwhile fails; see the type's contract.
func (d *Directory) ClearContent(context.Context) (int, error) {
	entries, err := os.ReadDir(filepath.Join(d.dir, "cas", "sha256"))
	if err != nil {
		return 0, err
	}
	return len(entries), d.sizes.clear(0, func() error {
		var errs []error
		for _, sub := range []string{"cas", "tmp"} {
			if err := os.RemoveAll(filepath.Join(d.dir, sub)); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(append(errs, makeSubdirectories(d.dir))...)
	})
}

// actionPath returns where the result for key, which must be valid, is kept.
func (d *Directory) actionPath(key digest.Digest) string {
	return filepath.Join(d.dir, "ac", key.Encoded())
}

// tagPath returns where the record of the tag name is kept.
func (d *Directory) tagPath(name string) string {
	return filepath.Join(d.dir, "tags", digest.FromString(name).Encoded())
}

// readRecord returns the record at path, decoded into v, which must be at most MaxRecordSize bytes,
// or false if there is none, or it can't be decoded, which is as good as none.
func readRecord(path string, v interface{ Validate() error }) (bool, error) {
	return readRecordWithin(path, MaxRecordSize, v)
}

// readRecordWithin is readRecord for a record of at most limit bytes.
func readRecordWithin(path string, limit int64, v interface{ Validate() error }) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer f.Close()
	data, err := io.ReadAll(limited(f, limit))
	if err != nil {
		return false, err
	}
	if int64(len(data)) > limit || json.Unmarshal(data, v) != nil || v.Validate() != nil {
		return false, nil
	}
	return true, nil
}

// writeRecord writes v, encoded, at path, replacing any file there, so that the last write to complete wins.
func (d *Directory) writeRecord(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return d.writeRecordBytes(path, data)
}

// writeRecordBytes writes data, an encoded record, at path, as writeRecord does.
func (d *Directory) writeRecordBytes(path string, data []byte) error {
	f, err := d.create()
	if err != nil {
		return err
	}
	defer f.discard()
	if _, err := f.Write(data); err != nil {
		return err
	}
	return d.commit(f, path)
}

// Result returns the latest result for key, or nil if there is none that can be read.
func (d *Directory) Result(_ context.Context, key digest.Digest) (*ActionResult, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	var r ActionResult
	ok, err := readRecord(d.actionPath(key), &r)
	if !ok || err != nil {
		return nil, err
	}
	return &r, nil
}

// SetResult records r as the latest result for key, replacing any earlier one.
func (d *Directory) SetResult(_ context.Context, key digest.Digest, r *ActionResult) error {
	if err := validateKey(key); err != nil {
		return err
	}
	if err := r.Validate(); err != nil {
		return err
	}
	return d.writeRecord(d.actionPath(key), r)
}

// Tag returns the record of the tag name, or nil if there is none that can be read.
func (d *Directory) Tag(_ context.Context, name string) (*TagRecord, error) {
	var r TagRecord
	ok, err := readRecord(d.tagPath(name), &r)
	if !ok || err != nil {
		return nil, err
	}
	return &r, nil
}

// SetTag records r for the tag name, replacing any earlier record.
func (d *Directory) SetTag(_ context.Context, name string, r *TagRecord) error {
	if err := r.Validate(); err != nil {
		return err
	}
	return d.writeRecord(d.tagPath(name), r)
}

// ClearResults removes every action result, but no tag record, returning how many there were, and advances the
// generation, which the file "generation" holds.
func (d *Directory) ClearResults(ctx context.Context) (int, error) {
	entries, err := os.ReadDir(filepath.Join(d.dir, "ac"))
	if err != nil {
		return 0, err
	}
	err = d.sizes.clear(slices.Index(sizedDirectories, "ac"), func() error {
		return errors.Join(os.RemoveAll(filepath.Join(d.dir, "ac")), makeSubdirectories(d.dir))
	})
	if err != nil {
		return len(entries), err
	}
	generation, err := d.Generation(ctx)
	if err != nil {
		return len(entries), err
	}
	return len(entries), d.writeRecord(d.generationPath(), generation+1)
}

// generationPath is where the generation is kept.
func (d *Directory) generationPath() string {
	return filepath.Join(d.dir, "generation")
}

// Generation returns how many times the results were cleared; a directory never cleared is at 0.
func (d *Directory) Generation(context.Context) (uint64, error) {
	data, err := os.ReadFile(d.generationPath())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("reading the build cache's generation: %w", err)
	}
	var generation uint64
	if err := json.Unmarshal(data, &generation); err != nil {
		return 0, fmt.Errorf("reading the build cache's generation: %w", err)
	}
	return generation, nil
}
