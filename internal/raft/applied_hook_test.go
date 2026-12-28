package raft

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
)

// change is one call of Config.Applied: the writes it reported and what a
// reader found under the watched key at that moment.
type change struct {
	writes []byte
	found  string
}

// watchApplied records every call of the hook of f.
func watchApplied(t *testing.T, db *pebbledb.DB, f *fsm, key string) *[]change {
	t.Helper()
	var calls []change
	f.applied = func(writes []byte) {
		value, closer, err := db.Get([]byte(key))
		found := "nothing"
		switch {
		case err == nil:
			found = string(value)
			_ = closer.Close()
		case !errors.Is(err, pebbledb.ErrNotFound):
			t.Errorf("read %s: %v", key, err)
		}
		calls = append(calls, change{writes: bytes.Clone(writes), found: found})
	}
	return &calls
}

// The hook hears of every entry after the entry can be read, with the bytes
// the leader proposed, and of nothing that changes nothing.
func TestAppliedReportsAnEntryOnceItCanBeRead(t *testing.T) {
	db, f := openFSMTestDB(t)
	f.opener = 1 // a record of the entry joins its batch
	f.recording.Store(true)
	calls := watchApplied(t, db, f, "codeq/k")
	set := func(value string) []byte {
		return buildBatchRepr(t, db, func(b *pebbledb.Batch) { _ = b.Set([]byte("codeq/k"), []byte(value), nil) })
	}
	entries := []*hraft.Log{
		{Index: 1, Type: hraft.LogCommand, Data: set("one")},
		{Index: 2, Type: hraft.LogNoop, Data: set("never")},
		{Index: 3, Type: hraft.LogCommand},
		{Index: 4, Type: hraft.LogCommand, Data: set("four")},
	}
	for _, entry := range entries {
		if res := f.Apply(entry); res != nil {
			t.Fatalf("entry %d: %v", entry.Index, res)
		}
	}
	if err, ok := f.Apply(&hraft.Log{Index: 5, Type: hraft.LogCommand, Data: []byte{1, 2}}).(error); !ok || err == nil {
		t.Fatal("a corrupt entry was applied")
	}
	want := []change{{writes: set("one"), found: "one"}, {writes: set("four"), found: "four"}}
	if !slices.EqualFunc(*calls, want, func(a, b change) bool { return a.found == b.found && bytes.Equal(a.writes, b.writes) }) {
		t.Fatalf("the hook heard %q, want %q", *calls, want)
	}
}

// A snapshot changes any key. Nobody can read the store between the moment it is
// emptied and the moment the snapshot is loaded (DB.View), so the hook hears of it
// when the state is whole again.
func TestAppliedReportsAReplacedState(t *testing.T) {
	source, leader := openFSMTestDB(t)
	if res := leader.Apply(&hraft.Log{Type: hraft.LogCommand, Data: buildBatchRepr(t, source, func(b *pebbledb.Batch) {
		_ = b.Set([]byte("codeq/k"), []byte("snapshot"), nil)
	})}); res != nil {
		t.Fatal(res)
	}
	snapshot := func() []byte {
		s := source.NewSnapshot()
		defer func() { _ = s.Close() }()
		var stream bytes.Buffer
		if err := statecopy.Write(&stream, s); err != nil {
			t.Fatal(err)
		}
		return stream.Bytes()
	}()

	db, f := openFSMTestDB(t)
	if err := db.Set([]byte("codeq/k"), []byte("old"), pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
	calls := watchApplied(t, db, f, "codeq/k")
	if err := f.Restore(io.NopCloser(bytes.NewReader(snapshot))); err != nil {
		t.Fatal(err)
	}
	heardOnce := func() {
		t.Helper()
		if len(*calls) != 1 || (*calls)[0].found != "snapshot" || len((*calls)[0].writes) != 0 {
			t.Fatalf("the hook heard %q, want one change of any key that shows the snapshot", *calls)
		}
	}
	heardOnce()

	// A stream that ends early leaves part of a state, and nobody can read that
	// either. The next one that is loaded to its end is the change.
	*calls = nil
	if err := f.Restore(io.NopCloser(bytes.NewReader(snapshot[:len(snapshot)-1]))); err == nil {
		t.Fatal("half a snapshot was restored without an error")
	}
	if len(*calls) != 0 {
		t.Fatalf("the hook heard %q of a restore that failed", *calls)
	}
	if err := f.Restore(io.NopCloser(bytes.NewReader(snapshot))); err != nil {
		t.Fatal(err)
	}
	heardOnce()
}
