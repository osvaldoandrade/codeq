package server

import (
	"errors"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// All groups of a restored cluster begin in the same term, also when its first
// start is interrupted between two of them. Before that it is the time of the start.
func TestTheGroupsOfARestoredClusterBeginTogether(t *testing.T) {
	rt := &pebbleRuntime{cfg: &config.Config{}}
	for shard := range 3 {
		db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		marker := datadir.Marker{NumShards: 3, ShardIndex: shard, ClusterID: "new"}
		if err := datadir.MarkRestored(db.Writer(), db.OpenMarks(), marker, datadir.Restored{ClusterID: "old", Index: 90, Term: 4}); err != nil {
			t.Fatal(err)
		}
		rt.dbs = append(rt.dbs, db)
	}
	start := func() uint64 {
		t.Helper()
		known, err := datadir.History(rt.dbs[0].Raw())
		if err != nil {
			t.Fatal(err)
		}
		h, err := rt.begin(known)
		kept, keptErr := datadir.History(rt.dbs[0].Raw())
		if err != nil || keptErr != nil || kept.Began != h.Began {
			t.Fatalf("the node goes on with %+v, %v and has kept %+v, %v", h, err, kept, keptErr)
		}
		return h.Began
	}

	if began := start(); began != 0 {
		t.Errorf("a node that forms no cluster has begun one in term %d", began)
	}
	rt.cfg.Raft.Bootstrap = true
	now := uint64(time.Now().UnixMicro())
	first := start()
	second := start()
	if first < now || second <= first {
		t.Errorf("two starts before any group has begun, at %d: %d and %d", now, first, second)
	}
	for shard, db := range rt.dbs {
		b := db.Raw().NewBatch()
		if err := errors.Join(datadir.EndRestored(db.Raw(), b), b.Commit(pebbledb.Sync), b.Close()); err != nil {
			t.Fatal(err)
		}
		if began := start(); began != second {
			t.Errorf("once the group of shard %d has begun, the others begin in term %d, want %d", shard, began, second)
		}
	}
}
