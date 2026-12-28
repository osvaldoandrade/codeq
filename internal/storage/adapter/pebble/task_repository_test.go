package pebble

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestEnqueueClaimComplete(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	cmd := domain.CmdGenerateMaster

	enq, err := repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, "")
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if enq.Status != domain.StatusPending {
		t.Fatalf("expected status PENDING, got %s", enq.Status)
	}

	got, ok, err := repo.Claim(ctx, "w1", []domain.Command{cmd}, 60, 50, 3, "")
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if got.ID != enq.ID {
		t.Fatalf("expected %s, got %s", enq.ID, got.ID)
	}
	if got.Status != domain.StatusInProgress {
		t.Fatalf("expected INPROG, got %s", got.Status)
	}
	if got.WorkerID != "w1" {
		t.Fatalf("expected worker w1, got %s", got.WorkerID)
	}

	if _, err := repo.Heartbeat(ctx, got.ID, "w1", "", 120); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
}

func TestPriorityOrder(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	cmd := domain.CmdGenerateMaster

	low, _ := repo.Enqueue(ctx, cmd, `{"p":0}`, 0, "", 3, "", "", "", time.Time{}, "")
	high, _ := repo.Enqueue(ctx, cmd, `{"p":9}`, 9, "", 3, "", "", "", time.Time{}, "")
	mid, _ := repo.Enqueue(ctx, cmd, `{"p":5}`, 5, "", 3, "", "", "", time.Time{}, "")

	for i, want := range []*domain.Task{high, mid, low} {
		got, ok, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
		if err != nil || !ok {
			t.Fatalf("claim %d: ok=%v err=%v", i, ok, err)
		}
		if got.ID != want.ID {
			t.Fatalf("claim %d: expected %s, got %s", i, want.ID, got.ID)
		}
	}
}

func TestFIFOWithinPriority(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	cmd := domain.CmdGenerateMaster

	a, _ := repo.Enqueue(ctx, cmd, `{"o":"a"}`, 5, "", 3, "", "", "", time.Time{}, "")
	b, _ := repo.Enqueue(ctx, cmd, `{"o":"b"}`, 5, "", 3, "", "", "", time.Time{}, "")
	c, _ := repo.Enqueue(ctx, cmd, `{"o":"c"}`, 5, "", 3, "", "", "", time.Time{}, "")

	for i, want := range []*domain.Task{a, b, c} {
		got, ok, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
		if err != nil || !ok {
			t.Fatalf("claim %d: ok=%v err=%v", i, ok, err)
		}
		if got.ID != want.ID {
			t.Fatalf("claim %d: expected %s (%d), got %s", i, want.ID, i, got.ID)
		}
	}
}

func TestNackDelayedThenReclaim(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	// Make reconcile eager — the test would otherwise wait 500ms.
	repo.reconcile.interval = 0
	cmd := domain.CmdGenerateMaster

	enq, _ := repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, "")
	claimed, _, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	returned, err := repo.Nack(ctx, claimed.ID, "w", "", coretask.Nack{Reason: "EPHEMERAL"}, coretask.Limits{MaxAttempts: 3})
	if err != nil {
		t.Fatalf("nack: %v", err)
	}
	if returned.DeadLettered {
		t.Fatal("did not expect DLQ on first nack")
	}
	if returned.DelaySeconds != 0 {
		t.Fatalf("expected delay=0, got %d", returned.DelaySeconds)
	}

	// MoveDueDelayed surfaces the just-nacked task immediately (visibleAt=now).
	again, ok, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
	if err != nil || !ok {
		t.Fatalf("re-claim: ok=%v err=%v", ok, err)
	}
	if again.ID != enq.ID {
		t.Fatalf("expected same id back, got %s vs %s", again.ID, enq.ID)
	}
}

func TestNackEventuallyDLQ(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 1)
	repo.reconcile.interval = 0
	cmd := domain.CmdGenerateMaster

	// Only a claim increments attempts. With maxAttempts=3 the sequence is:
	// claim(1)→nack(1)→ready → claim(2)→nack(2)→ready → claim(3)→nack(3)→DLQ.
	_, _ = repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, "")
	for i := range 3 {
		c, _, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
		if err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		if c == nil {
			t.Fatalf("claim %d: no task", i)
		}
		returned, err := repo.Nack(ctx, c.ID, "w", "", coretask.Nack{Reason: "ERR"}, coretask.Limits{MaxAttempts: 3})
		if err != nil {
			t.Fatalf("nack %d: %v", i, err)
		}
		if last := i == 2; returned.DeadLettered != last {
			t.Fatalf("nack %d: %+v, want the DLQ on the third nack only", i, returned)
		}
	}
}

// TestDelayedCounterFastPath verifies the moveDueDelayedForTenant fast
// path: with zero delayed entries for a (cmd, tenant) the iter is
// skipped entirely. We can't observe the skip directly (it's an internal
// alloc win), but we can pin the externally-visible invariants: the count
// stays at zero with no delayed activity, goes up when Nack/Enqueue write
// to delayed, and goes back to zero after a successful sweep. A regression
// in any of these would re-introduce the Phase-0 alloc hotspot or — worse —
// leave real delayed tasks stranded.
func TestDelayedCounterFastPath(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	repo.reconcile.interval = 0
	cmd := domain.CmdGenerateMaster

	if got := delayedIn(repo, cmd, ""); got != 0 {
		t.Fatalf("initial counter must be zero, got %d", got)
	}

	// A non-delayed enqueue must not bump the counter (it goes straight
	// to pending).
	if _, err := repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, ""); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if got := delayedIn(repo, cmd, ""); got != 0 {
		t.Fatalf("pending enqueue must not bump delayed counter, got %d", got)
	}

	// A delayed enqueue bumps it.
	if _, err := repo.Enqueue(ctx, cmd, `{"x":2}`, 5, "", 3, "", "", "", time.Now().Add(time.Hour), ""); err != nil {
		t.Fatalf("delayed enqueue: %v", err)
	}
	if got := delayedIn(repo, cmd, ""); got != 1 {
		t.Fatalf("delayed enqueue must bump counter to 1, got %d", got)
	}

	claimed, ok, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}

	// delaySeconds 0 returns the task to the ready queue. It must not
	// enter the delayed bucket.
	if returned, err := repo.Nack(ctx, claimed.ID, "w", "", coretask.Nack{Reason: "EPHEMERAL"}, coretask.Limits{MaxAttempts: 3}); err != nil {
		t.Fatalf("nack: %v", err)
	} else if returned.DelaySeconds != 0 {
		t.Fatalf("nack delay: got %d, want 0", returned.DelaySeconds)
	}
	if got := delayedIn(repo, cmd, ""); got != 1 {
		t.Fatalf("immediate nack must not bump the delayed counter, got %d", got)
	}
	again, ok, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
	if err != nil || !ok || again.ID != claimed.ID {
		t.Fatalf("immediate requeue: ok=%v id=%v err=%v", ok, again, err)
	}
	if got := delayedIn(repo, cmd, ""); got != 1 {
		t.Fatalf("future delayed task must remain, got %d", got)
	}
}

// TestDelayedCounterRecovery: persisted delayed entries from a prior
// process lifecycle must be reflected in the counter after Open so the
// fast-path skip doesn't strand them.
func TestDelayedCounterRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db1, err := Open(Options{Path: dir})
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	repo1 := NewTaskRepository(db1, time.UTC, "fixed", 1, 5)
	cmd := domain.CmdGenerateMaster
	for i := range 3 {
		if _, err := repo1.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Now().Add(time.Hour), ""); err != nil {
			t.Fatalf("seed enqueue %d: %v", i, err)
		}
	}
	if got := delayedIn(repo1, cmd, ""); got != 3 {
		t.Fatalf("seed counter must be 3, got %d", got)
	}
	_ = db1.Close()

	db2, err := Open(Options{Path: dir})
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	repo2 := NewTaskRepository(db2, time.UTC, "fixed", 1, 5)
	if got := delayedIn(repo2, cmd, ""); got != 3 {
		t.Fatalf("recovered counter must be 3, got %d", got)
	}
}

func TestIdempotencyReturnsOriginal(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	cmd := domain.CmdGenerateMaster

	a, err := repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "job-7", "", "", time.Time{}, "")
	if err != nil {
		t.Fatalf("enq1: %v", err)
	}
	b, err := repo.Enqueue(ctx, cmd, `{"x":2}`, 5, "", 3, "job-7", "", "", time.Time{}, "")
	if err != nil {
		t.Fatalf("enq2: %v", err)
	}
	if a.ID != b.ID {
		t.Fatalf("expected same id for idempotency key, got %s vs %s", a.ID, b.ID)
	}
}

// TestAdminQueuesAggregates is a regression for the nil-int64 panic on
// first sighting of a bucket: out[bucket].(int64) blew up the admin
// endpoint when the map entry didn't exist yet.
func TestAdminQueuesAggregates(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	cmd := domain.CmdGenerateMaster

	for range 3 {
		if _, err := repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, "", "", "", time.Time{}, ""); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	out, err := repo.AdminQueues(ctx, "")
	if err != nil {
		t.Fatalf("AdminQueues: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("AdminQueues returned no buckets")
	}
	var total int64
	for _, v := range out {
		n, ok := v.(int64)
		if !ok {
			t.Fatalf("bucket value not int64: %T %v", v, v)
		}
		total += n
	}
	if total != 3 {
		t.Fatalf("total entries=%d, want 3", total)
	}
}

// The names of queues come from clients. What the claims remember about a queue goes
// when it says nothing any more.
func TestClaimsForgetTheQueuesTheyAskedFor(t *testing.T) {
	size := func(m *sync.Map) (n int) {
		m.Range(func(any, any) bool { n++; return true })
		return n
	}

	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	for i := range 20 {
		cmd := domain.Command(fmt.Sprintf("RENDER_%d", i))
		if _, err := repo.Enqueue(t.Context(), cmd, `{}`, 0, "", 3, "", "", "", time.Now().Add(time.Hour), "acme"); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := repo.Claim(t.Context(), "w", []domain.Command{cmd}, 60, 50, 3, "acme"); ok || err != nil {
			t.Fatalf("claim of a delayed task: %v, %v", ok, err)
		}
	}
	if n := size(&repo.delayedMoves); n != 0 {
		t.Errorf("the delayed tasks of %d queues are taken after the claims", n)
	}

	tracker := reconcileTracker{interval: time.Second}
	const begin = int64(time.Hour)
	for i := range 1000 {
		if !tracker.shouldRunAt(begin, domain.Command(fmt.Sprintf("RENDER_%d", i)), "acme") {
			t.Fatalf("the first claim of queue %d does not look for expired leases", i)
		}
	}
	later := begin + int64(forgetInterval)
	for _, step := range []struct {
		after time.Duration
		cmd   domain.Command
		runs  bool
	}{{-500 * time.Millisecond, "MAIL", true}, {0, "RENDER_1", true}, {0, "MAIL", false}, {time.Second, "MAIL", true}} {
		if runs := tracker.shouldRunAt(later+int64(step.after), step.cmd, "acme"); runs != step.runs {
			t.Errorf("%s after a minute and %s: %v, want %v", step.cmd, step.after, runs, step.runs)
		}
	}
	if n := size(&tracker.last); n != 2 {
		t.Errorf("%d queues are remembered, want the two of the last second", n)
	}
}
