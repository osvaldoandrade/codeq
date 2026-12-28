package datadir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

var fromBackup = Restored{ClusterID: "cluster-old", Index: 812, Term: 3}

// restoreInto makes a directory as a restore leaves it.
func restoreInto(t *testing.T, path string, numShards int) {
	t.Helper()
	for i := range numShards {
		dir := ShardPath(path, numShards, i)
		makeStore(t, dir, holding, 0, i)
		store := openStore(t, dir)
		m := Marker{NumShards: numShards, ShardIndex: i, ClusterID: "cluster-new", CreatedBy: testBuild}
		if err := MarkRestored(walsync.NewWriter(store.DB(), true), store.Marks(), m, fromBackup); err != nil {
			t.Fatal(err)
		}
		closeStore(t, store)
	}
}

// Whatever happens before the state has entered a Raft log, the next start has
// to know that it still must.
func TestARestoredStoreIsKnownUntilItsStateIsInALog(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	restoreInto(t, path, 2)
	expect := func(when string, format int, restored bool) {
		t.Helper()
		d, markers, err := start(t, path, 2)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if d.Adopted() {
			t.Errorf("%s: the directory was adopted", when)
		}
		for i, m := range markers {
			if m.FormatVersion != format || (m.Restored != nil) != restored || m.CreatedBy != testBuild || m.ShardIndex != i {
				t.Errorf("%s: the marker of shard %d is %+v", when, i, m)
			}
			if restored && m.Restored != nil && *m.Restored != fromBackup {
				t.Errorf("%s: shard %d comes from %+v", when, i, *m.Restored)
			}
		}
	}
	expect("the first start", RestoredFormatVersion, true)
	expect("the second start", RestoredFormatVersion, true)
	// A start that ends before it has renewed the marker.
	closeStore(t, openStore(t, ShardPath(path, 2, 0)))
	expect("after an interrupted start", RestoredFormatVersion, true)
	if _, _, err := start(t, path, 4); !errors.As(err, new(*ShardCountError)) {
		t.Fatalf("with another number of shards: %v", err)
	}
	// The mark of a node that joins has the same format, and takes it along only when
	// nothing else needs it.
	for _, joining := range []bool{true, false} {
		store := openStore(t, ShardPath(path, 2, 0))
		if _, err := Joining(store.DB(), true, joining); err != nil {
			t.Fatal(err)
		}
		closeStore(t, store)
		expect(fmt.Sprintf("on a node that joins: %t", joining), RestoredFormatVersion, true)
	}

	for i := range 2 {
		store := openStore(t, ShardPath(path, 2, i))
		b := store.DB().NewBatch()
		if err := EndRestored(store.DB(), b); err != nil {
			t.Fatal(err)
		}
		if m, _, err := ReadMarker(store.DB()); err != nil || m.Restored == nil {
			t.Fatalf("the marker has changed before the batch: %+v, %v", m, err)
		}
		if err := errors.Join(b.Commit(pebbledb.Sync), b.Close()); err != nil {
			t.Fatal(err)
		}
		closeStore(t, store)
	}
	expect("with the state in a log", FormatVersion, false)
}

// The stores can look complete while the restore still writes: only the file
// tells.
func TestHalfARestoreIsRefused(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	restoreInto(t, path, 2)
	file := filepath.Join(path, UnfinishedRestore)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := start(t, path, 2)
	var unfinished *UnfinishedRestoreError
	if !errors.As(err, &unfinished) || unfinished.Path != path || !strings.Contains(err.Error(), path) {
		t.Fatalf("start = %v, want an UnfinishedRestoreError", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, _, err := start(t, path, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(path, "missing"), 1, testBuild); err == nil {
		t.Error("a directory that does not exist was opened")
	}
}
