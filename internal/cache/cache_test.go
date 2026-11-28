package cache

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/spf13/afero"
	"github.com/vamos-build/vamos/internal/testenv"
)

// TestPutFileChanged checks that a file that changes while it is stored is described by the content stored,
// not the content it had when it was first read.
func TestPutFileChanged(t *testing.T) {
	fsys := &testenv.EditedFs{Fs: afero.NewMemMapFs(), File: "/a.txt", Edit: "new"}
	testenv.Must(t, afero.WriteFile(fsys.Fs, "/a.txt", []byte("old"), 0o644))
	d := newTestDirectory(t)
	b, _, err := PutFile(t.Context(), d, fsys, "/a.txt", 100<<20)
	testenv.Must(t, err)
	data, err := d.Read(t.Context(), b, 100)
	testenv.Must(t, err)
	if b.Digest != digest.FromBytes(data) || string(data) != "new" {
		t.Errorf("stored %q as %s, want %q under its own digest", data, b.Digest, "new")
	}
}

// TestPutFileEndless checks that PutFile reads no more of a file than its limit allows,
// so that a file that keeps growing, such as a log, can't fill the store.
func TestPutFileEndless(t *testing.T) {
	fsys := &endlessFs{Fs: afero.NewMemMapFs()}
	testenv.Must(t, afero.WriteFile(fsys.Fs, "/log", nil, 0o644))
	d := newTestDirectory(t)
	if _, _, err := PutFile(t.Context(), d, fsys, "/log", 10); !errors.Is(err, ErrOverLimit) {
		t.Errorf("PutFile = %v, want %v", err, ErrOverLimit)
	}
	if n := countBlobs(t, d); n != 0 {
		t.Errorf("the store holds %d blobs, want none", n)
	}
}

// TestPutFileCorrupt checks that a file whose content the store holds corrupt, as far as Has can tell,
// is stored again.
func TestPutFileCorrupt(t *testing.T) {
	fsys := afero.NewMemMapFs()
	testenv.Must(t, afero.WriteFile(fsys, "/a.txt", []byte("content"), 0o644))
	d := newTestDirectory(t)
	b, stored, err := PutFile(t.Context(), d, fsys, "/a.txt", 100)
	testenv.Must(t, err)
	if !stored {
		t.Error("the first put didn't store the file")
	}
	testenv.Must(t, os.WriteFile(d.blobPath(b), []byte("truncated"[:3]), 0o600))
	if _, stored, err := PutFile(t.Context(), d, fsys, "/a.txt", 100); err != nil || !stored {
		t.Errorf("PutFile over a corrupt blob stored = %v, %v; want it stored again", stored, err)
	}
	if data, err := d.Read(t.Context(), b, 100); err != nil || string(data) != "content" {
		t.Errorf("after storing again, Read = %q, %v", data, err)
	}
}

// endlessFs is a filesystem whose files never end.
// Reading more than a mebibyte of one fails, rather than running until the disk is full.
type endlessFs struct {
	afero.Fs
}

// Open opens the file name, which never ends.
func (f *endlessFs) Open(name string) (afero.File, error) {
	file, err := f.Fs.Open(name)
	return &endlessFile{File: file}, err
}

// endlessFile is a file of endless zeros.
type endlessFile struct {
	afero.File
	read int
}

// Read fills p with zeros, or fails once a mebibyte has been read.
func (f *endlessFile) Read(p []byte) (int, error) {
	if f.read += len(p); f.read > 1<<20 {
		return 0, errors.New("read more than a mebibyte of an endless file")
	}
	clear(p)
	return len(p), nil
}

// TestLogReplay checks that a recorded log replays each stream's output in its original order.
func TestLogReplay(t *testing.T) {
	d := newTestDirectory(t)
	log, err := NewLog()
	testenv.Must(t, err)
	defer log.Discard()
	var stdout, stderr bytes.Buffer
	out := log.Writer(StreamStdout, &stdout)
	errOut := log.Writer(StreamStderr, &stderr)
	mustWrite(t, out, "one\n")
	mustWrite(t, errOut, "two\n")
	mustWrite(t, out, "three\n")
	if stdout.String() != "one\nthree\n" || stderr.String() != "two\n" {
		t.Fatalf("passed on stdout %q and stderr %q", stdout.String(), stderr.String())
	}

	saved, err := log.Save(t.Context(), d)
	testenv.Must(t, err)
	f, err := d.Get(t.Context(), *saved)
	testenv.Must(t, err)
	defer f.Close()
	var both strings.Builder
	testenv.Must(t, ReplayLog(t.Context(), f, prefixWriter{"out: ", &both}, prefixWriter{"err: ", &both}))
	if want := "out: one\nerr: two\nout: three\n"; both.String() != want {
		t.Errorf("replayed %q, want %q", both.String(), want)
	}

	empty, err := NewLog()
	testenv.Must(t, err)
	if b, err := empty.Save(t.Context(), d); b != nil || err != nil {
		t.Errorf("saved log with nothing written = %v, %v; want none", b, err)
	}
	empty.Discard()
	for _, l := range []*LogRecorder{log, empty} {
		if l.file != nil {
			t.Errorf("the log's temporary file %s is left behind", l.file.Name())
		}
	}
}

// TestLogTruncated checks that a log stops recording at its cap, ending with a marker on stderr,
// while the output still reaches its destination, and that a log that isn't whole is reported.
func TestLogTruncated(t *testing.T) {
	d := newTestDirectory(t)
	log, err := NewLog()
	testenv.Must(t, err)
	defer log.Discard()
	var stdout bytes.Buffer
	out := log.Writer(StreamStdout, &stdout)
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	for range MaxLogSize/len(chunk) + 2 {
		if _, err := out.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if stdout.Len() != (MaxLogSize/len(chunk)+2)*len(chunk) {
		t.Errorf("the destination got %d bytes, want all of the output", stdout.Len())
	}
	saved, err := log.Save(t.Context(), d)
	testenv.Must(t, err)
	if saved.Size > MaxLogSize {
		t.Errorf("the log holds %d bytes, more than %d", saved.Size, MaxLogSize)
	}
	data, err := d.Read(t.Context(), *saved, MaxLogSize)
	testenv.Must(t, err)
	testenv.Must(t, CheckLog(data))
	var replayedOut, replayedErr bytes.Buffer
	testenv.Must(t, ReplayLog(t.Context(), bytes.NewReader(data), &replayedOut, &replayedErr))
	if replayedErr.String() != Truncated || replayedOut.Len() == 0 || replayedOut.Len() >= stdout.Len() {
		t.Errorf("replayed %d bytes of stdout and %q on stderr; want some of the output, then the marker",
			replayedOut.Len(), replayedErr.String())
	}
	if err := CheckLog(data[:len(data)-3]); err == nil {
		t.Error("CheckLog accepted a log cut short")
	}
}

// prefixWriter writes each write to w after prefix.
type prefixWriter struct {
	prefix string
	w      *strings.Builder
}

// Write writes b after the prefix.
func (p prefixWriter) Write(b []byte) (int, error) {
	p.w.WriteString(p.prefix)
	return p.w.Write(b)
}

// newTestDirectory returns empty stores in a temporary directory.
func newTestDirectory(t *testing.T) *Directory {
	t.Helper()
	d, err := OpenDirectory(t.TempDir())
	testenv.Must(t, err)
	return d
}

// countBlobs returns how many blobs d holds.
func countBlobs(t *testing.T, d *Directory) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(d.dir, "cas", "sha256"))
	testenv.Must(t, err)
	return len(entries)
}

// mustWrite writes s to w, failing the test if it can't.
func mustWrite(t *testing.T, w io.Writer, s string) {
	t.Helper()
	if _, err := io.WriteString(w, s); err != nil {
		t.Fatal(err)
	}
}

// TestReplayLogJoinsRecords checks that a replay joins a log's consecutive records of a stream into writes of at most
// replayChunk bytes, so that a log of many short writes, as a command that prints line by line records, replays in
// few writes, keeping every byte and the order of the streams, and that a record longer than that is passed on too.
func TestReplayLogJoinsRecords(t *testing.T) {
	d := newTestDirectory(t)
	log, err := NewLog()
	testenv.Must(t, err)
	defer log.Discard()
	out := log.Writer(StreamStdout, io.Discard)
	errOut := log.Writer(StreamStderr, io.Discard)
	var want strings.Builder
	want.WriteString("[out]")
	for i := range 10000 {
		line := fmt.Sprintf("Get:%d http://example.com/pool/package-%d.deb\n", i, i)
		mustWrite(t, out, line)
		want.WriteString(line)
	}
	mustWrite(t, errOut, "warning\n")
	long := strings.Repeat("x", replayChunk+1)
	mustWrite(t, out, "short\n")
	mustWrite(t, out, long)
	mustWrite(t, out, "end\n")
	want.WriteString("[err]warning\n[out]short\n" + long + "end\n")
	saved, err := log.Save(t.Context(), d)
	testenv.Must(t, err)
	data, err := d.Read(t.Context(), *saved, MaxLogSize)
	testenv.Must(t, err)

	var both strings.Builder
	var writes []int
	last := ""
	record := func(stream string) io.Writer {
		return writerFunc(func(p []byte) (int, error) {
			writes = append(writes, len(p))
			if stream != last { // so that the order of the streams shows
				both.WriteString("[" + stream + "]")
				last = stream
			}
			both.Write(p)
			return len(p), nil
		})
	}
	testenv.Must(t, ReplayLog(t.Context(), bytes.NewReader(data), record("out"), record("err")))
	if both.String() != want.String() {
		t.Errorf("replayed %d bytes, not the %d the log recorded in its order", both.Len(), want.Len())
	}
	// The 10000 lines, about 550 kB, take 9 writes; then the warning, the short line, the long record, in pieces,
	// and the end.
	if len(writes) > 16 {
		t.Errorf("replayed the log's %d records in %d writes, want them joined into few", 10000+4, len(writes))
	}
	for i, n := range writes {
		if n > replayChunk {
			t.Errorf("write %d is %d bytes, more than replayChunk, %d", i, n, replayChunk)
		}
	}
}

// writerFunc is an io.Writer of a function.
type writerFunc func(p []byte) (int, error)

// Write calls the function.
func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestReplayLogRejectsMalformed checks that a log whose record names a stream no log has, is cut short, or is longer
// than a log holds, fails as a log that isn't whole, once the records before it, and what there is of one cut short,
// are written,
// rather than panicking or reading on through a record as headers.
func TestReplayLogRejectsMalformed(t *testing.T) {
	for _, example := range []struct {
		name string
		log  []byte
		good string // what the records before the bad one hold
	}{
		{
			name: "a record of no stream",
			log:  []byte("\x00\x05hello"),
		},
		{
			name: "a record of an unknown stream after a good one",
			log:  []byte("\x01\x03hi\n\x07\x05hello"),
			good: "hi\n",
		},
		{
			name: "a record cut short",
			log:  []byte("\x01\x03hi\n\x02\x05hel"),
			good: "hi\nhel",
		},
		{
			name: "a record longer than a log holds",
			log:  binary.AppendUvarint([]byte{StreamStdout}, 1<<63),
		},
	} {
		t.Run(example.name, func(t *testing.T) {
			if err := CheckLog(example.log); err == nil {
				t.Error("CheckLog took the log as whole")
			}
			var out bytes.Buffer
			if err := ReplayLog(t.Context(), bytes.NewReader(example.log), &out, &out); err == nil {
				t.Error("ReplayLog took the log as whole")
			}
			if out.String() != example.good {
				t.Errorf("replayed %q, want the good records before the bad one, %q", out.String(), example.good)
			}
		})
	}
}

// TestReplayLogCancelledWritesWhatItRead checks that a replay whose context ends between records still writes the
// records it had read, as one that wrote each as it went would have, and reports why it stopped.
func TestReplayLogCancelledWritesWhatItRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log := []byte("\x01\x06hello\n\x01\x06world\n")
	// The replay reads the whole log at once, and finds the context ended after its first record.
	r := readerFunc(func(p []byte) (int, error) {
		cancel()
		n := copy(p, log)
		log = log[n:]
		if n == 0 {
			return 0, io.EOF
		}
		return n, nil
	})
	var out bytes.Buffer
	if err := ReplayLog(ctx, r, &out, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("ReplayLog = %v, want %v", err, context.Canceled)
	}
	if out.String() != "hello\n" {
		t.Errorf("a replay cancelled after its first record wrote %q, want %q", out.String(), "hello\n")
	}
}

// readerFunc is an io.Reader of a function.
type readerFunc func(p []byte) (int, error)

// Read calls the function.
func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestReplayLogCancelledByAWrite checks that a replay whose context ends while it writes, as one does when the watcher
// it writes to goes away, stops at the end of the record that write was of, rather than reading and writing the
// records after it.
func TestReplayLogCancelledByAWrite(t *testing.T) {
	for _, example := range []struct {
		name string
		log  []byte
		want string // what stdout gets: the records up to the end of the one the cancelling write was of
	}{
		{
			name: "at a change of stream",
			log:  []byte("\x01\x03hi\n\x02\x04err\n\x01\x03hi\n"),
			want: "hi\n",
		},
		{
			name: "within a long record",
			log: append(binary.AppendUvarint([]byte{StreamStdout}, replayChunk+1),
				append(bytes.Repeat([]byte("x"), replayChunk+1), "\x02\x04err\n"...)...),
			want: strings.Repeat("x", replayChunk+1),
		},
	} {
		t.Run(example.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var out, errOut bytes.Buffer
			stdout := writerFunc(func(p []byte) (int, error) {
				cancel()
				return out.Write(p)
			})
			if err := ReplayLog(ctx, bytes.NewReader(example.log), stdout, &errOut); !errors.Is(err, context.Canceled) {
				t.Errorf("ReplayLog = %v, want %v", err, context.Canceled)
			}
			if out.String() != example.want {
				t.Errorf("stdout got %d bytes, want the %d up to the end of the record the cancelling write was of",
					out.Len(), len(example.want))
			}
			if errOut.Len() != 0 {
				t.Errorf("a replay cancelled by a write to stdout went on to write %q to stderr", errOut.String())
			}
		})
	}
}

// TestReplayLogShortWrite checks that a writer that takes less than it is given, without saying why, fails a replay.
func TestReplayLogShortWrite(t *testing.T) {
	short := writerFunc(func(p []byte) (int, error) { return len(p) - 1, nil })
	err := ReplayLog(t.Context(), bytes.NewReader([]byte("\x01\x03hi\n")), short, io.Discard)
	if !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("ReplayLog = %v, want %v", err, io.ErrShortWrite)
	}
}

// TestReplayLogRejectsARecordPastTheCap checks that a record just longer than a log holds fails a replay from its
// header, even when its bytes are all there, rather than once they run out.
func TestReplayLogRejectsARecordPastTheCap(t *testing.T) {
	header := binary.AppendUvarint([]byte{StreamStdout}, MaxLogSize+1)
	var written int64
	out := writerFunc(func(p []byte) (int, error) {
		written += int64(len(p))
		return len(p), nil
	})
	body := io.LimitReader(zeros{}, MaxLogSize+1)
	if err := ReplayLog(t.Context(), io.MultiReader(bytes.NewReader(header), body), out, out); err == nil {
		t.Error("ReplayLog took a record longer than a log holds")
	}
	if written != 0 {
		t.Errorf("a replay wrote %d bytes of a record longer than a log holds", written)
	}
}

// zeros is an endless io.Reader of zero bytes.
type zeros struct{}

// Read fills p with zeros.
func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// TestReplayLogReadError checks that a replay fails with an error reading its log, labelled as one, even one that
// comes with the last bytes of a piece of a long record, and from a reader that would go on to give the rest.
func TestReplayLogReadError(t *testing.T) {
	broken := errors.New("broken")
	first := append(binary.AppendUvarint([]byte{StreamStdout}, replayChunk+1),
		bytes.Repeat([]byte("x"), replayChunk)...)
	rest := []byte("x")
	r := readerFunc(func(p []byte) (int, error) {
		if len(first) > 0 {
			n := copy(p, first)
			first = first[n:]
			if len(first) == 0 { // the error comes with the last of the first piece
				return n, broken
			}
			return n, nil
		}
		n := copy(p, rest)
		rest = rest[n:]
		if n == 0 {
			return 0, io.EOF
		}
		return n, nil
	})
	var out bytes.Buffer
	err := ReplayLog(t.Context(), r, &out, io.Discard)
	if !errors.Is(err, broken) || !strings.Contains(err.Error(), "reading log: ") {
		t.Errorf("ReplayLog = %v, want %v, labelled as reading the log", err, broken)
	}
	if out.Len() != replayChunk || len(rest) != 1 {
		t.Errorf("replayed %d bytes and left %d unread, want the %d read before the error and none after it",
			out.Len(), len(rest), replayChunk)
	}
}
