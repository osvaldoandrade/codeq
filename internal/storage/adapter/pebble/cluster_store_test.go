package pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

const (
	firstClusterID  = "cluster-a"
	secondClusterID = "cluster-b"
)

func loadRecord(t *testing.T, store *ClusterStore) clusterversion.State {
	t.Helper()
	state, found, err := store.Load()
	if err != nil || !found {
		t.Fatalf("Load = %+v, %t, %v", state, found, err)
	}
	return state
}

func TestClusterStoreRaisesTheRecordOfANodeWithoutRaft(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	store := NewClusterStore(db, nil)
	if state, found, err := store.Load(); found || err != nil {
		t.Fatalf("Load on a new store = %+v, %t, %v", state, found, err)
	}
	steps := []struct {
		to   clusterversion.Version
		want clusterversion.State
	}{
		{to: 1, want: clusterversion.State{ID: firstClusterID, Version: 1}},
		{to: 3, want: clusterversion.State{ID: firstClusterID, Version: 3}},
		{to: 2, want: clusterversion.State{ID: firstClusterID, Version: 3}}, // never down
	}
	for i, step := range steps {
		// Only the first raise takes the new ID: the cluster has one then.
		newID := firstClusterID
		if i > 0 {
			newID = secondClusterID
		}
		if err := store.Raise(ctx, step.to, newID); err != nil {
			t.Fatalf("Raise(%d): %v", step.to, err)
		}
		if got := loadRecord(t, store); got != step.want {
			t.Fatalf("after Raise(%d) the record is %+v, want %+v", step.to, got, step.want)
		}
	}
	if err := db.Set(ClusterKey(), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	var malformed *clusterversion.MalformedStateError
	if err := store.Raise(ctx, 4, secondClusterID); !errors.As(err, &malformed) {
		t.Fatalf("Raise over a malformed record = %v", err)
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
// predecessor wrote. Raising before it has would give the cluster a second ID.
func TestANewLeaderRaisesTheRecordOfItsPredecessor(t *testing.T) {
	ctx := context.Background()
	f := newFailover(t)
	first, second := NewClusterStore(f.before.db, f.before.guardedWrite), NewClusterStore(f.after.db, f.after.guardedWrite)
	if err := first.Raise(ctx, 1, firstClusterID); err != nil {
		t.Fatal(err)
	}
	if err := second.Raise(ctx, 2, secondClusterID); !isNotLeader(err) {
		t.Fatalf("a follower raised the version: %v", err)
	}
	f.elect()
	if _, found, _ := second.Load(); found {
		t.Fatal("the new leader has applied the record already; the test shows nothing")
	}
	if err := second.Raise(ctx, 2, secondClusterID); err != nil {
		t.Fatal(err)
	}
	if got := loadRecord(t, second); got != (clusterversion.State{ID: firstClusterID, Version: 2}) {
		t.Fatalf("record = %+v, want version 2 under the first ID", got)
	}
}

// The leadership can be lost and won back between the read and the write,
// with another leader's record in between.
func TestARaiseIsBoundToTheLeadershipOfItsRead(t *testing.T) {
	f := newFailover(t)
	store := NewClusterStore(f.before.db, func(value []byte, epoch uint64) error {
		f.before.lead(3)
		return f.before.guardedWrite(value, epoch)
	})
	if err := store.Raise(context.Background(), 1, firstClusterID); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Raise = %v, want ErrNotLeader", err)
	}
	if _, found, _ := store.Load(); found {
		t.Fatal("the stale record was written")
	}
}

// The raise loop runs in the background, also while the server shuts down.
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
	if err := store.Raise(context.Background(), 1, firstClusterID); !errors.Is(err, ErrClosed) {
		t.Errorf("Raise on a closed store = %v, want ErrClosed", err)
	}
}

// A snapshot lists its keys in order, and a node judges it by the first one.
func TestTheClusterRecordIsTheFirstReplicatedKey(t *testing.T) {
	prefixes := []string{
		pTasks, pResults, pIdempo, pDedupe, pLease, pTTL, pQueue, pSub, pSubEvent, pSubThrottle, pSubRR,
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
