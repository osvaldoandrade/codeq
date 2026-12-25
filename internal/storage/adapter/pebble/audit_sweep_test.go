package pebble

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// auditKeep is how long the walks of these tests keep a record. At testNow the
// record from wasOver is over, and the one from justKept is the oldest that
// stays.
const auditKeep = 24 * time.Hour

var (
	justKept = testNow.Add(-auditKeep)
	wasOver  = justKept.Add(-time.Nanosecond)
)

// storeTrail stores n records of a tenant from the same moment, all in one
// batch that no replicator sees.
func storeTrail(t *testing.T, db *DB, tenant string, at time.Time, n int) {
	t.Helper()
	b := db.Batch()
	defer b.Close()
	for i := range n {
		record := audit.Record{ID: fmt.Sprintf("%06d", i), At: at, TenantID: tenant, Action: audit.TopicUpsert, Outcome: audit.Succeeded}
		if err := b.Set(auditKey(record), []byte(asJSON(t, record)), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
}

// expectTrail fails the test unless the shard has the wanted number of records
// from before testNow-auditKeep, and of later ones.
func expectTrail(t *testing.T, db *DB, over, kept int) {
	t.Helper()
	it, err := db.Iter([]byte(auditKeyPrefix), prefixEnd([]byte(auditKeyPrefix)))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	gotOver, gotKept := 0, 0
	for valid := it.First(); valid; valid = it.Next() {
		if bytes.Compare(it.Key()[len(auditPrefixOf(it.Key())):], auditTime(justKept)) < 0 {
			gotOver++
		} else {
			gotKept++
		}
	}
	if err := it.Error(); err != nil {
		t.Fatal(err)
	}
	if gotOver != over || gotKept != kept {
		t.Errorf("the trail has %d records that are over and %d others, want %d and %d", gotOver, gotKept, over, kept)
	}
}

// expectWalk runs the walk once and fails the test unless it removes the wanted
// number of records.
func expectWalk(t *testing.T, w *auditWalk, removed int) {
	t.Helper()
	res, err := w.run(t.Context(), testNow)
	if want := (sweepResult{due: removed, done: removed}); err != nil || res != want {
		t.Errorf("walk = %+v, %v; want %+v", res, err, want)
	}
}

// TestTheAuditWalkRemovesWhatIsOver: a record goes once it is older than it is
// kept, whatever its tenant, and nothing else does.
func TestTheAuditWalkRemovesWhatIsOver(t *testing.T) {
	db := openTestDB(t)
	storeTrail(t, db, "", wasOver, 1)
	storeTrail(t, db, "acme", wasOver.Add(-time.Hour), 2)
	storeTrail(t, db, "acme", wasOver, 1)
	storeTrail(t, db, "acme", justKept, 1)
	storeTrail(t, db, "acme-2", testNow, 1)
	storeTrail(t, db, "globex", wasOver, 3)
	neighbors := [][]byte{[]byte("codeq/admin/audit"), []byte("codeq/admin/audit0")}
	for _, key := range neighbors {
		if err := db.Set(key, []byte("not a record")); err != nil {
			t.Fatal(err)
		}
	}

	w := &auditWalk{db: db, keep: auditKeep}
	expectWalk(t, w, 7)
	expectTrail(t, db, 0, 2)
	var left []string
	for _, record := range wholeTrail(t, db) {
		left = append(left, record.TenantID+" "+record.At.String())
	}
	if want := []string{"acme-2 " + testNow.String(), "acme " + justKept.String()}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}
	for _, key := range neighbors {
		if stored, err := db.Has(key); err != nil || !stored {
			t.Errorf("the walk removed %q (%v)", key, err)
		}
	}
	expectWalk(t, w, 0)

	// An empty trail is no error either.
	expectWalk(t, &auditWalk{db: openTestDB(t), keep: auditKeep}, 0)
}

// sizeReplicator applies writes like a leader and notes how many operations each
// of them had.
type sizeReplicator struct {
	switchReplicator
	sizes []uint32
}

func (r *sizeReplicator) Replicate(repr []byte) error {
	_, count := pebbledb.ReadBatch(repr)
	r.sizes = append(r.sizes, count)
	return r.switchReplicator.Replicate(repr)
}

// TestTheAuditWalkIsBounded: neither a commit nor a tick grows with the number
// of records that are over. The next tick goes on where the last one stopped.
func TestTheAuditWalkIsBounded(t *testing.T) {
	const share = auditSweepChunk * auditSweepSteps
	db := openTestDB(t)
	storeTrail(t, db, "acme", wasOver, share+10)
	storeTrail(t, db, "acme", testNow, 1)
	storeTrail(t, db, "globex", wasOver, 5)
	repl := &sizeReplicator{switchReplicator: switchReplicator{db: db.Raw()}}
	db.AttachReplicator(repl)

	w := &auditWalk{db: db, keep: auditKeep}
	expectWalk(t, w, share)
	expectTrail(t, db, 15, 1)
	if want := slices.Repeat([]uint32{auditSweepChunk}, auditSweepSteps); !slices.Equal(repl.sizes, want) {
		t.Errorf("the commits had %v operations, want %v", repl.sizes, want)
	}
	expectWalk(t, w, 15)
	expectTrail(t, db, 0, 1)
	expectWalk(t, w, 0)
	if commits := len(repl.sizes); commits != auditSweepSteps+1 {
		t.Errorf("%d commits, want %d: one that removes nothing is not written", commits, auditSweepSteps+1)
	}
}

// TestTheAuditWalkReachesEveryTenant: tenants whose records all stay use up the
// share of a tick too. They must not keep it from the tenants behind them, nor
// from the ones before them once it has come to the end.
func TestTheAuditWalkReachesEveryTenant(t *testing.T) {
	const share = auditSweepChunk * auditSweepSteps
	db := openTestDB(t)
	for i := range share {
		storeTrail(t, db, fmt.Sprintf("m-%06d", i), testNow, 1)
	}
	storeTrail(t, db, "z", wasOver, 1)

	w := &auditWalk{db: db, keep: auditKeep}
	expectWalk(t, w, 0)
	storeTrail(t, db, "a", wasOver, 1)
	expectWalk(t, w, 1)
	expectTrail(t, db, 1, share)
	expectWalk(t, w, 1)
	expectTrail(t, db, 0, share)
}

// TestAFailedAuditWalkLosesNoRecord: what a commit did not remove is removed by
// a later tick.
func TestAFailedAuditWalkLosesNoRecord(t *testing.T) {
	db := openTestDB(t)
	storeTrail(t, db, "acme", wasOver, auditSweepChunk+10)
	failure := errors.New("replication failed")
	repl := &lastingReplicator{switchReplicator: switchReplicator{db: db.Raw()}, writes: 1, err: failure}
	db.AttachReplicator(repl)

	w := &auditWalk{db: db, keep: auditKeep}
	for range 2 {
		if _, err := w.run(t.Context(), testNow); !errors.Is(err, failure) {
			t.Fatalf("walk = %v, want the failure of the commit", err)
		}
		expectTrail(t, db, 10, 0)
	}
	repl.writes = 1
	expectWalk(t, w, 10)
	expectTrail(t, db, 0, 0)
}

// TestACanceledAuditWalkStops: the server that shuts down waits for one step,
// not for a tick.
func TestACanceledAuditWalkStops(t *testing.T) {
	db := openTestDB(t)
	storeTrail(t, db, "acme", wasOver, 2*auditSweepChunk+1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := &auditWalk{db: db, keep: auditKeep}
	if res, err := w.run(ctx, testNow); !errors.Is(err, context.Canceled) || res.done != auditSweepChunk {
		t.Errorf("walk = %+v, %v; want one step", res, err)
	}
	expectWalk(t, w, auditSweepChunk+1)
}

// TestTheReaperSweepsTheTrail on the leader, and when it is told how long a
// record is kept.
func TestTheReaperSweepsTheTrail(t *testing.T) {
	// reaped returns a store with a record that is over and one that is not,
	// and a reaper that runs until the test ends.
	reaped := func(opts ReaperOptions) *DB {
		db := openTestDB(t)
		storeTrail(t, db, "acme", wasOver, 1)
		storeTrail(t, db, "acme", testNow, 1)
		opts.LeaseInterval, opts.TTLInterval = time.Hour, time.Millisecond
		r := NewReaper(db, time.UTC, slog.New(slog.DiscardHandler), opts)
		r.now = func() time.Time { return testNow }
		t.Cleanup(r.Start(t.Context()))
		return db
	}
	var asked atomic.Int32
	follower := reaped(ReaperOptions{AuditRetention: auditKeep, LeaderGate: func() bool { asked.Add(1); return false }})
	keepsAll := reaped(ReaperOptions{})
	leader := reaped(ReaperOptions{AuditRetention: auditKeep, LeaderGate: func() bool { return true }})

	wait.Until(t, 10*time.Second, "the reaper to remove the record that is over", func() bool {
		return len(wholeTrail(t, leader)) == 1
	})
	expectTrail(t, leader, 0, 1)
	wait.Until(t, 10*time.Second, "the reaper of the follower to have ticked", func() bool { return asked.Load() > 10 })
	expectTrail(t, follower, 1, 1)
	expectTrail(t, keepsAll, 1, 1)
}
