package statestream

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

func openStore(t *testing.T, state map[string]string) *pebbledb.DB {
	t.Helper()
	db, err := pebbledb.Open("", &pebbledb.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for key, value := range state {
		if err := db.Set([]byte(key), []byte(value), pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func streamOf(t *testing.T, db *pebbledb.DB) []byte {
	t.Helper()
	state := db.NewSnapshot()
	defer func() { _ = state.Close() }()
	var stream bytes.Buffer
	if err := Write(&stream, state); err != nil {
		t.Fatal(err)
	}
	return stream.Bytes()
}

func contentOf(t *testing.T, db *pebbledb.DB) map[string]string {
	t.Helper()
	content := map[string]string{}
	it, err := db.NewIter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()
	for ok := it.First(); ok; ok = it.Next() {
		content[string(it.Key())] = string(it.Value())
	}
	return content
}

// load reads a stream into an empty store and returns what it holds then.
func load(t *testing.T, stream []byte, keep func(key []byte) bool) (map[string]string, error) {
	t.Helper()
	entries, err := NewReader(bytes.NewReader(stream))
	if err != nil {
		return nil, err
	}
	db := openStore(t, nil)
	err = Load(entries, walsync.NewWriter(db, false), keep)
	return contentOf(t, db), err
}

func TestTheReplicatedRangeAndNothingElseComesBack(t *testing.T) {
	state := map[string]string{
		ClusterKey:          `{"clusterId":"c"}`,
		"codeq/":            "the first key of the range",
		"codeq/empty":       "",
		"codeq/q/a\x00\xff": "\x00\x01",
		"codeq/tasks/large": strings.Repeat("x", 3<<20), // longer than a buffer and than a batch
		"codeq/~":           "the last",
	}
	for i := range 3 * batchEntries {
		state[fmt.Sprintf("codeq/tasks/%05d", i)] = strconv.Itoa(i)
	}
	outside := map[string]string{"codeq": "before", "codeq0": "behind", "local/marker": "of the node", "raft/log/1": "of the node"}
	db := openStore(t, state)
	for key, value := range outside {
		if err := db.Set([]byte(key), []byte(value), pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	got, err := load(t, streamOf(t, db), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, state) {
		t.Fatalf("%d entries came back, want the %d of the range", len(got), len(state))
	}
}

func TestAnEmptyStateIsAStream(t *testing.T) {
	stream := streamOf(t, openStore(t, nil))
	if want := "CDQS\x00\x00\x00\x01\x00"; string(stream) != want {
		t.Fatalf("the stream of an empty store is %q, want %q", stream, want)
	}
	if got, err := load(t, stream, nil); err != nil || len(got) != 0 {
		t.Fatalf("load = %v, %v", got, err)
	}
}

// Raft snapshots of every release have this form. A change here needs a new
// version of the format.
func TestTheFormatDoesNotChange(t *testing.T) {
	stream := streamOf(t, openStore(t, map[string]string{"codeq/a": "1", "codeq/b": ""}))
	want := "CDQS\x00\x00\x00\x01" +
		"\x01\x00\x00\x00\x07codeq/a\x00\x00\x00\x011" +
		"\x01\x00\x00\x00\x07codeq/b\x00\x00\x00\x00" +
		"\x00"
	if string(stream) != want {
		t.Fatalf("the stream is\n%q, want\n%q", stream, want)
	}
}

// One iterator reads a part of the state only, and the next one goes on where
// it ended. What the store does in between must not show.
func TestTheStateIsTheOneOfTheSnapshotAcrossIterators(t *testing.T) {
	db := openStore(t, map[string]string{"codeq/a": "1", "codeq/b": "22", "codeq/c": "333", "codeq/d": "4"})
	state := db.NewSnapshot()
	defer func() { _ = state.Close() }()
	// Each iterator writes one entry, and the store changes after it.
	changes := []func() error{
		func() error { return db.Set([]byte("codeq/b"), []byte("later"), pebbledb.NoSync) },
		func() error { return db.Delete([]byte("codeq/c"), pebbledb.NoSync) },
		func() error {
			return errors.Join(db.Set([]byte("codeq/cc"), []byte("new"), pebbledb.NoSync), db.Flush())
		},
	}
	seen := []string{}
	next := []byte(Prefix)
	for next != nil {
		var part bytes.Buffer
		bw := bufio.NewWriter(&part)
		var err error
		if next, err = writeRange(bw, state, next, 1); err != nil {
			t.Fatal(err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatal(err)
		}
		seen = append(seen, part.String())
		if len(changes) > 0 {
			if err := changes[0](); err != nil {
				t.Fatal(err)
			}
			changes = changes[1:]
		}
	}
	want := []string{
		"\x01\x00\x00\x00\x07codeq/a\x00\x00\x00\x011",
		"\x01\x00\x00\x00\x07codeq/b\x00\x00\x00\x0222",
		"\x01\x00\x00\x00\x07codeq/c\x00\x00\x00\x03333",
		"\x01\x00\x00\x00\x07codeq/d\x00\x00\x00\x014",
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("the parts are\n%q, want\n%q", seen, want)
	}
}

func TestLoadLeavesOutWhatKeepRefuses(t *testing.T) {
	stream := streamOf(t, openStore(t, map[string]string{"codeq/a": "1", "codeq/b": "2", "codeq/c": "3"}))
	got, err := load(t, stream, func(key []byte) bool { return string(key) != "codeq/b" })
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"codeq/a": "1", "codeq/c": "3"}; !maps.Equal(got, want) {
		t.Fatalf("the store holds %v, want %v", got, want)
	}
}

// A stream that ends early must never look like a whole one, wherever it ends.
func TestAStreamThatEndsEarlyIsNoticedAtEveryByte(t *testing.T) {
	stream := streamOf(t, openStore(t, map[string]string{"codeq/a": "1", "codeq/bb": "22"}))
	for n := range stream {
		_, err := load(t, stream[:n], nil)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("the first %d of %d bytes: %v, want io.ErrUnexpectedEOF", n, len(stream), err)
		}
	}
}

func TestWhatIsNoStreamIsRefused(t *testing.T) {
	const header = "CDQS\x00\x00\x00\x01"
	var malformed *MalformedError
	var version *VersionError
	for name, tc := range map[string]struct {
		stream string
		want   any
	}{
		"another file":               {"XXXX\x00\x00\x00\x01\x00", &malformed},
		"a later version":            {"CDQS\x00\x00\x00\x63\x00", &version},
		"an unknown tag":             {header + "\x02", &malformed},
		"a key of the node":          {header + "\x01\x00\x00\x00\x0alocal/mark\x00\x00\x00\x00\x00", &malformed},
		"a key behind the range":     {header + "\x01\x00\x00\x00\x06codeq0\x00\x00\x00\x00\x00", &malformed},
		"an empty key":               {header + "\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00", &malformed},
		"the same key twice":         {header + strings.Repeat("\x01\x00\x00\x00\x07codeq/a\x00\x00\x00\x00", 2) + "\x00", &malformed},
		"keys that are not in order": {header + "\x01\x00\x00\x00\x07codeq/b\x00\x00\x00\x00\x01\x00\x00\x00\x07codeq/a\x00\x00\x00\x00\x00", &malformed},
	} {
		if _, err := load(t, []byte(tc.stream), nil); !errors.As(err, tc.want) {
			t.Errorf("%s: %v, want a %T", name, err, tc.want)
		}
	}
	if (&VersionError{Found: 99}).Error() != "the state stream has version 99 and this build reads version 1" {
		t.Errorf("the message is %q", (&VersionError{Found: 99}).Error())
	}
}

// The length of a field is only a claim. One that is damaged must not make the
// reader ask for gigabytes.
func TestADamagedLengthTakesNoMemory(t *testing.T) {
	stream := []byte("CDQS\x00\x00\x00\x01\x01\xff\xff\xff\xffcodeq/a")
	allocated := testing.Benchmark(func(b *testing.B) {
		b.Helper()
		b.ReportAllocs()
		for range b.N {
			if _, err := load(t, stream, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
				b.Fatalf("load = %v", err)
			}
		}
	}).AllocedBytesPerOp()
	if allocated > 64<<20 {
		t.Fatalf("a stream of %d bytes took %d bytes of memory", len(stream), allocated)
	}
}

func TestTheReaderStaysAtItsEnd(t *testing.T) {
	r, err := NewReader(bytes.NewReader(append(streamOf(t, openStore(t, map[string]string{"codeq/a": "1"})), "more"...)))
	if err != nil {
		t.Fatal(err)
	}
	if key, value, err := r.Next(); err != nil || string(key) != "codeq/a" || string(value) != "1" {
		t.Fatalf("Next = %q, %q, %v", key, value, err)
	}
	for range 2 {
		if _, _, err := r.Next(); !errors.Is(err, io.EOF) || errors.Unwrap(err) != nil { // io.EOF itself, as from an io.Reader
			t.Fatalf("Next behind the last entry = %v, want io.EOF", err)
		}
	}
}

// failing writes so many bytes and then fails.
type failing struct{ left int }

var errFull = errors.New("no space left")

func (f *failing) Write(p []byte) (int, error) {
	if len(p) > f.left {
		return 0, errFull
	}
	f.left -= len(p)
	return len(p), nil
}

func TestAFailedWriteIsReported(t *testing.T) {
	state := map[string]string{"codeq/a": strings.Repeat("x", 3*bufferSize)}
	db := openStore(t, state)
	snapshot := db.NewSnapshot()
	defer func() { _ = snapshot.Close() }()
	for _, room := range []int{0, bufferSize, 3 * bufferSize} {
		if err := Write(&failing{left: room}, snapshot); !errors.Is(err, errFull) {
			t.Errorf("with room for %d bytes: %v", room, err)
		}
	}
}
