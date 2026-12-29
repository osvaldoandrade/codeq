package pebble

import (
	"context"
	"log/slog"
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// workerSubscriptionRecords is what v0.8.0 stores for a worker subscription that
// has been called: one key of each kind.
func workerSubscriptionRecords() map[string]string {
	ends := string(be8(1798500000))
	return map[string]string{
		"codeq/sub/s1":                           `{"id":"s1","tenantId":"tenant-a","callbackUrl":"https://worker.example/hook","eventTypes":["render"],"expiresAt":"2026-12-28T20:40:00Z"}`,
		"codeq/sub_event/render/" + ends + "/s1": "tenant-a",
		"codeq/sub_throttle/s1":                  ends,
		"codeq/sub_rr/render/tenant-a/group":     string(be8(1)),
	}
}

// storeWorkerSubscription writes the records of a worker subscription.
func storeWorkerSubscription(t *testing.T, db *DB) {
	t.Helper()
	for key, value := range workerSubscriptionRecords() {
		if err := db.Set([]byte(key), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
}

// holdsWorkerSubscription reports whether the store has all records of a worker
// subscription. It fails the test for a store that has some of them.
func holdsWorkerSubscription(t *testing.T, db *DB) bool {
	t.Helper()
	stored, records := snapshotStore(t, db), workerSubscriptionRecords()
	held := 0
	for key := range records {
		if _, ok := stored[key]; ok {
			held++
		}
	}
	if held != 0 && held != len(records) {
		t.Fatalf("the store has %d of %d records of a worker subscription", held, len(records))
	}
	return held > 0
}

// logOf returns a logger and what it has written. Read it only when nothing logs.
func logOf() (*slog.Logger, *strings.Builder) {
	var log strings.Builder
	return slog.New(slog.NewTextHandler(&log, nil)), &log
}

func always() bool { return true }

// The sweep removes the records of worker subscriptions in one commit and says so
// once. It leaves everything else, also what is right next to them.
func TestTheRecordsOfWorkerSubscriptionsAreRemoved(t *testing.T) {
	db := openTestDB(t)
	enqueueTask(t, NewTaskRepository(db, time.UTC, "fixed", 1, 5), 0, time.Time{}, "tenant-a")
	for _, key := range []string{
		"codeq/sub", "codeq/sub.", "codeq/sub0", "codeq/sub_event", "codeq/sub_event0", "codeq/sub_other/x",
		"codeq/sub_rr0", "codeq/sub_throttle0", "codeq/subscriptions/x", "codeq/admin/topics/sub/x",
	} {
		if err := db.Set([]byte(key), []byte("something else")); err != nil {
			t.Fatal(err)
		}
	}
	want := snapshotStore(t, db)
	storeWorkerSubscription(t, db)

	logger, log := logOf()
	commits := 0
	db.onWrite = func() { commits++ }
	sweep := NewWorkerSubscriptionSweep(db, logger, always)
	for range 2 {
		if done, err := sweep.sweep(); err != nil || !done {
			t.Fatalf("sweep = %v, %v; want it to be done", done, err)
		}
	}
	if got := snapshotStore(t, db); !maps.Equal(got, want) {
		t.Errorf("the store has %d keys after the sweep, want the %d others as they were", len(got), len(want))
	}
	if commits != 1 || strings.Count(log.String(), "event=codeq_worker_subscriptions_removed") != 1 {
		t.Errorf("two runs made %d commits and logged %q; want one of each", commits, log)
	}
}

// In a Raft group the leader removes the records. Another node is done when it has
// applied that, and it finds the records until then: it may lead before.
func TestOnlyTheLeaderRemovesWorkerSubscriptions(t *testing.T) {
	f := newFailover(t)
	storeWorkerSubscription(t, f.before.db)
	f.share(t)
	logger, log := logOf()
	leader, follower := NewWorkerSubscriptionSweep(f.before.db, logger, always), NewWorkerSubscriptionSweep(f.after.db, logger, always)
	expect := func(step string, s *WorkerSubscriptionSweep, want bool) {
		t.Helper()
		if done, err := s.sweep(); err != nil || done != want {
			t.Fatalf("%s: done %v, %v; want %v", step, done, err, want)
		}
		if held := holdsWorkerSubscription(t, s.db); held == want {
			t.Fatalf("%s: the store holds the records: %v", step, held)
		}
	}
	written := f.after.repl.log.len()
	expect("a follower", follower, false)
	if got := f.after.repl.log.len(); got != written || log.Len() != 0 {
		t.Fatalf("the follower wrote %d entries and logged %q", got-written, log)
	}
	expect("the leader", leader, true)
	expect("a follower that has not applied the removal", follower, false)
	f.share(t)
	expect("a follower that has", follower, true)
}

// The sweep waits until every node can do without the records, tries again after a
// commit that failed, and ends when the records are gone.
func TestTheSweepOfWorkerSubscriptionsEndsWhenItIsDone(t *testing.T) {
	db := openTestDB(t)
	storeWorkerSubscription(t, db)
	repl := &switchReplicator{db: db.Raw()}
	repl.fail.Store(true)
	db.AttachReplicator(repl)

	var asked, refused atomic.Int64
	var upgraded atomic.Bool
	db.onWrite = func() {
		if refused.Add(1) == 3 {
			repl.fail.Store(false)
		}
	}
	logger, log := logOf()
	sweep := NewWorkerSubscriptionSweep(db, logger, func() bool { asked.Add(1); return upgraded.Load() })
	sweep.again = time.Millisecond
	ended := make(chan struct{})
	stopped := sweep.Start(t.Context())
	go func() { stopped(); close(ended) }()

	wait.Until(t, wait.DefaultTimeout, "the sweep to ask three times", func() bool { return asked.Load() >= 3 })
	if !holdsWorkerSubscription(t, db) || refused.Load() != 0 {
		t.Fatalf("the sweep did not wait for the upgrade: it tried %d commits", refused.Load())
	}
	upgraded.Store(true)
	select {
	case <-ended:
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("the sweep goes on")
	}
	if holdsWorkerSubscription(t, db) {
		t.Error("the sweep ended and left the records")
	}
	warned, removed := strings.Count(log.String(), "level=WARN"), strings.Count(log.String(), "event=codeq_worker_subscriptions_removed")
	if warned != 2 || removed != 1 {
		t.Errorf("logged %d warnings and %d times that the records are gone, want 2 and 1:\n%s", warned, removed, log)
	}
}

// A server that stops does not wait for the cluster to be upgraded.
func TestTheSweepOfWorkerSubscriptionsEndsWithTheServer(t *testing.T) {
	db := openTestDB(t)
	storeWorkerSubscription(t, db)
	logger, log := logOf()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := NewWorkerSubscriptionSweep(db, logger, func() bool { return false }).Start(ctx)
	cancel()
	stopped()
	if !holdsWorkerSubscription(t, db) || log.Len() != 0 {
		t.Errorf("the sweep changed the store or logged %q", log)
	}
}
