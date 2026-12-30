package pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

const (
	firstClusterID  = "cluster-a"
	secondClusterID = "cluster-b"
)

func loadRecord(t *testing.T, store *ClusterStore) clusterid.State {
	t.Helper()
	state, found, err := store.Load()
	if err != nil || !found {
		t.Fatalf("Load = %+v, %t, %v", state, found, err)
	}
	return state
}

func TestClusterStoreWritesTheRecordOfANodeWithoutRaft(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	store := NewClusterStore(db, nil)
	if state, found, err := store.Load(); found || err != nil {
		t.Fatalf("Load on a new store = %+v, %t, %v", state, found, err)
	}
	// Only the first write takes the new ID: the cluster has one then.
	for _, newID := range []string{firstClusterID, secondClusterID} {
		if err := store.Write(ctx, newID); err != nil {
			t.Fatalf("Write(%s): %v", newID, err)
		}
		if got := loadRecord(t, store); got != (clusterid.State{ID: firstClusterID}) {
			t.Fatalf("after Write(%s) the record is %+v, want the first ID", newID, got)
		}
	}
	if err := db.Set(ClusterKey(), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	var malformed *clusterid.MalformedStateError
	if err := store.Write(ctx, secondClusterID); !errors.As(err, &malformed) {
		t.Fatalf("Write over a malformed record = %v", err)
	}
}

// guardedWrite replicates the record of a voter the way raft.DB.SetGuarded
// does: only in the leadership it was decided in.
func (v *voter) guardedWrite(value []byte, epoch uint64) error {
	if !v.repl.IsLeader() || v.repl.LeadershipEpoch() != epoch {
		return ErrNotLeader
	}
	b := v.db.Raw().NewBatch()
	defer b.Close()
	if err := b.Set(ClusterKey(), value, nil); err != nil {
		return err
	}
	return v.repl.Replicate(b.Repr())
}

// A leader that has just won an election may not have applied the record its
// predecessor wrote. Writing before it has would give the cluster a second ID.
func TestANewLeaderKeepsTheRecordOfItsPredecessor(t *testing.T) {
	ctx := context.Background()
	f := newFailover(t)
	first, second := NewClusterStore(f.before.db, f.before.guardedWrite), NewClusterStore(f.after.db, f.after.guardedWrite)
	if err := first.Write(ctx, firstClusterID); err != nil {
		t.Fatal(err)
	}
	if err := second.Write(ctx, secondClusterID); !isNotLeader(err) {
		t.Fatalf("a follower wrote the record: %v", err)
	}
	f.elect()
	if _, found, _ := second.Load(); found {
		t.Fatal("the new leader has applied the record already; the test shows nothing")
	}
	if err := second.Write(ctx, secondClusterID); err != nil {
		t.Fatal(err)
	}
	if got := loadRecord(t, second); got != (clusterid.State{ID: firstClusterID}) {
		t.Fatalf("record = %+v, want the first ID", got)
	}
}

// The leadership can be lost and won back between the read and the write,
// with another leader's record in between.
func TestAWriteIsBoundToTheLeadershipOfItsRead(t *testing.T) {
	f := newFailover(t)
	store := NewClusterStore(f.before.db, func(value []byte, epoch uint64) error {
		f.before.lead(3)
		return f.before.guardedWrite(value, epoch)
	})
	if err := store.Write(context.Background(), firstClusterID); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Write = %v, want ErrNotLeader", err)
	}
	if _, found, _ := store.Load(); found {
		t.Fatal("the stale record was written")
	}
}

// The record is written in the background, also while the server shuts down.
func TestClusterStoreAnswersAfterTheStoreClosed(t *testing.T) {
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	store := NewClusterStore(db, nil)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(); !errors.Is(err, ErrClosed) {
		t.Errorf("Load on a closed store = %v, want ErrClosed", err)
	}
	if err := store.Write(context.Background(), firstClusterID); !errors.Is(err, ErrClosed) {
		t.Errorf("Write on a closed store = %v, want ErrClosed", err)
	}
}

// A snapshot lists its keys in order, and a node judges it by the first one.
func TestTheClusterRecordIsTheFirstReplicatedKey(t *testing.T) {
	prefixes := []string{
		pTasks, pResults, pIdempo, pDedupe, pLease, pTTL, pQueue,
		pAbsolute, pAbsoluteRefs, pAbsoluteTopics, absoluteCountKey, topicKeyPrefix, scheduleKeyPrefix,
	}
	for _, prefix := range prefixes {
		if prefix <= clusterKey {
			t.Errorf("%q sorts before the cluster record %q", prefix, clusterKey)
		}
	}
	if clusterKey <= namespace {
		t.Errorf("the cluster record %q is outside the replicated range", clusterKey)
	}
}

func TestOpenPinsThePebbleFormat(t *testing.T) {
	if got := openTestDB(t).Raw().FormatMajorVersion(); got != datadir.PebbleFormat {
		t.Fatalf("the store has Pebble format %d, want %d", got, datadir.PebbleFormat)
	}
}
