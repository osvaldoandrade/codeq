package statecopy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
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

// load copies a stream into an empty store and returns what that holds then.
func load(t *testing.T, stream []byte, keep func(key []byte) bool) (map[string]string, error) {
	t.Helper()
	entries, err := statestream.NewReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	db := openStore(t, nil)
	loaded := Load(entries, walsync.NewWriter(db, false), keep)
	content := map[string]string{}
	it, err := db.NewIter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()
	for ok := it.First(); ok; ok = it.Next() {
		content[string(it.Key())] = string(it.Value())
	}
	return content, loaded
}

func TestTheReplicatedRangeAndNothingElseIsCopied(t *testing.T) {
	state := map[string]string{
		statestream.ClusterKey: `{"clusterId":"c"}`,
		"codeq/":               "the first key of the range",
		"codeq/empty":          "",
		"codeq/tasks/large":    strings.Repeat("x", 3*batchBytes),
		"codeq/~":              "the last",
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
		t.Fatalf("%d entries were copied, want the %d of the range", len(got), len(state))
	}
}

// One iterator reads a part of the state only, and the next one goes on where
// it ended. What the store does in between must not show.
func TestTheStateIsTheOneOfTheSnapshotAcrossIterators(t *testing.T) {
	state := map[string]string{"codeq/a": "1", "codeq/b": "22", "codeq/c": "333", "codeq/d": "4"}
	db := openStore(t, state)
	view := db.NewSnapshot()
	defer func() { _ = view.Close() }()
	var copied bytes.Buffer
	stream, err := statestream.NewWriter(&copied)
	if err != nil {
		t.Fatal(err)
	}
	// Each iterator copies one entry, and the store changes after it.
	changes := []func() error{
		func() error { return db.Set([]byte("codeq/b"), []byte("later"), pebbledb.NoSync) },
		func() error { return db.Delete([]byte("codeq/c"), pebbledb.NoSync) },
		func() error {
			return errors.Join(db.Set([]byte("codeq/cc"), []byte("new"), pebbledb.NoSync), db.Flush())
		},
		func() error { return nil },
	}
	next := []byte(statestream.Prefix)
	for i, change := range changes {
		if next == nil {
			t.Fatalf("the state ended after %d of %d entries", i, len(changes))
		}
		if next, err = writeRange(stream, view, next, 1); err != nil {
			t.Fatal(err)
		}
		if err := change(); err != nil {
			t.Fatal(err)
		}
	}
	if next != nil {
		t.Fatalf("there is more after the last entry, from %q on", next)
	}
	if err := stream.End(); err != nil {
		t.Fatal(err)
	}
	if got, err := load(t, copied.Bytes(), nil); err != nil || !maps.Equal(got, state) {
		t.Fatalf("copied %v, %v, want %v", got, err, state)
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

func TestAStreamThatIsCutOffDoesNotLoad(t *testing.T) {
	stream := streamOf(t, openStore(t, map[string]string{"codeq/a": "1", "codeq/b": "2"}))
	if _, err := load(t, stream[:len(stream)-1], nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Load = %v", err)
	}
}

type fullDisk struct{}

var errFull = errors.New("no space left")

func (fullDisk) Write([]byte) (int, error) { return 0, errFull }

func TestAFailedCopyIsReported(t *testing.T) {
	for _, value := range []string{"1", strings.Repeat("x", 1<<20)} { // held back until the end, and not
		view := openStore(t, map[string]string{"codeq/a": value}).NewSnapshot()
		if err := Write(fullDisk{}, view); !errors.Is(err, errFull) {
			t.Errorf("Write = %v", err)
		}
		_ = view.Close()
	}
}
