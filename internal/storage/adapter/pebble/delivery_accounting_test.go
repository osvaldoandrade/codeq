package pebble

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the repository to ADR 0016: the attempts of a
// task are its deliveries.

const (
	countTenant = "tenant-count"
	countWorker = "worker-count"
)

// countFixture is a store whose claims read a clock the test moves, so a task
// that waits for its retry is due as soon as the test says so.
type countFixture struct {
	db     *DB
	repo   *TaskRepository
	reaper *Reaper
	skew   time.Duration
	// webhook is the one of the tasks that the fixture creates.
	webhook string
}

func newCountFixture(t *testing.T) *countFixture {
	t.Helper()
	return countFixtureOn(openTestDB(t))
}

func countFixtureOn(db *DB) *countFixture {
	f := &countFixture{db: db}
	f.repo = NewTaskRepository(f.db, time.UTC, "fixed", 1, 5)
	f.repo.reconcile.interval = 0
	f.repo.clock = func() time.Time { return time.Now().Add(f.skew) }
	f.reaper = NewReaper(f.db, time.UTC, slog.Default(), ReaperOptions{
		BackoffPolicy: "fixed", BackoffBaseSeconds: 1, BackoffMaxSeconds: 5, OnDelayed: f.repo.NoteDelayed,
	})
	return f
}

func (f *countFixture) enqueue(t *testing.T, cmd domain.Command, maxAttempts int) *domain.Task {
	t.Helper()
	task, err := f.repo.Enqueue(context.Background(), cmd, `{}`, 0, f.webhook, maxAttempts, "", "", "", time.Time{}, countTenant)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return task
}

// claimNew creates a task of cmd and claims it.
func (f *countFixture) claimNew(t *testing.T, cmd domain.Command) *domain.Task {
	t.Helper()
	created := f.enqueue(t, cmd, 5)
	if task := f.claim(t, cmd); task != nil && task.ID == created.ID {
		return task
	}
	t.Fatalf("task %s of %s was not claimable", created.ID, cmd)
	return nil
}

// claim takes the next task of cmd, or nil when none is claimable.
func (f *countFixture) claim(t *testing.T, cmd domain.Command) *domain.Task {
	t.Helper()
	task, _, err := f.repo.Claim(context.Background(), countWorker, []domain.Command{cmd}, 60, 50, 3, countTenant)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return task
}

func (f *countFixture) claimMany(t *testing.T, cmd domain.Command) *domain.Task {
	t.Helper()
	tasks, err := f.repo.ClaimMany(context.Background(), countWorker, []domain.Command{cmd}, 60, 10, 50, 3, countTenant)
	if err != nil {
		t.Fatalf("claim many: %v", err)
	}
	if len(tasks) == 0 {
		return nil
	}
	return tasks[0]
}

// expireLease makes the lease of task end in the past.
func (f *countFixture) expireLease(t *testing.T, task *domain.Task) {
	t.Helper()
	expireLeaseOf(t, f.db, task.ID)
}

func (f *countFixture) stored(t *testing.T, id string) *domain.Task {
	t.Helper()
	task, err := f.repo.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return task
}

func (f *countFixture) deadLettered(t *testing.T, task *domain.Task) bool {
	t.Helper()
	entry, err := f.db.Has(KeyDLQ(task.Command, task.TenantID, task.ID))
	if err != nil {
		t.Fatalf("read the dead-letter entry: %v", err)
	}
	return entry
}

// TestMaxAttemptsIsTheNumberOfDeliveries: a task whose deliveries all fail is
// delivered exactly maxAttempts times, whichever way they fail and whichever
// way it is claimed, and the attempts of a claimed task are the number of the
// delivery in hand (#740).
func TestMaxAttemptsIsTheNumberOfDeliveries(t *testing.T) {
	f := newCountFixture(t)
	ctx := context.Background()
	failures := map[string]struct {
		fail   func(t *testing.T, task *domain.Task)
		reason string
	}{
		"nacked": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			if _, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{Reason: "boom"}, coretask.Limits{MaxAttempts: 3}); err != nil {
				t.Fatalf("nack: %v", err)
			}
		}, "boom"},
		"lease expired, found by the reaper": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			f.expireLease(t, task)
			if moved, err := f.reaper.sweepLeases(ctx); err != nil || moved != 1 {
				t.Fatalf("sweep moved %d, %v", moved, err)
			}
		}, "LEASE_EXPIRED"},
		"lease expired, found by a claim": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			f.expireLease(t, task)
			if early := f.claim(t, task.Command); early != nil {
				t.Fatalf("the claim that repaired the lease took %+v before its retry was due", early)
			}
		}, "LEASE_EXPIRED"},
	}
	claims := map[string]func(*testing.T, domain.Command) *domain.Task{"claim": f.claim, "claim many": f.claimMany}

	for failure, how := range failures {
		for claim, take := range claims {
			for _, maxAttempts := range []int{1, 2, 3, 5} {
				t.Run(fmt.Sprintf("%s/%s/maxAttempts %d", failure, claim, maxAttempts), func(t *testing.T) {
					cmd := domain.Command(fmt.Sprintf("count-%d-%d-%d", len(failure), len(claim), maxAttempts))
					created := f.enqueue(t, cmd, maxAttempts)
					deliveries := 0
					for task := take(t, cmd); task != nil; task = take(t, cmd) {
						deliveries++
						if task.Attempts != deliveries || deliveries > maxAttempts {
							t.Fatalf("delivery %d of at most %d shows attempts %d", deliveries, maxAttempts, task.Attempts)
						}
						how.fail(t, task)
						f.skew += time.Hour // the retry is due
					}
					if deliveries != maxAttempts {
						t.Fatalf("delivered %d times, want %d", deliveries, maxAttempts)
					}
					got := f.stored(t, created.ID)
					if got.Status != domain.StatusFailed || got.Attempts != maxAttempts || got.Error != how.reason || !f.deadLettered(t, got) {
						t.Fatalf("after its last delivery the task is %+v; want it dead-lettered with %d attempts and error %q", got, maxAttempts, how.reason)
					}
				})
			}
		}
	}
}

// TestNackWithBackoffFollowsThePolicyAndTheAttempts: the delay the server
// chooses is the one an expired lease gets. It grows with the attempts, never
// passes the maximum, and is reported to the worker. A nack that does not ask
// for it keeps its own delay, and 0 is still claimable at once.
func TestNackWithBackoffFollowsThePolicyAndTheAttempts(t *testing.T) {
	ctx := context.Background()
	f := newCountFixture(t)
	f.repo.backoffPolicy, f.repo.backoffBaseSeconds, f.repo.backoffMaxSeconds = "exponential", 5, 60
	want := []int{10, 20, 40, 60, 60} // 5 * 2^attempts, at most 60

	const nacked, expired = domain.Command("backoff-nack"), domain.Command("backoff-lease")
	f.enqueue(t, nacked, len(want)+1)
	f.enqueue(t, expired, len(want)+1)
	// expectDue bounds the due time of a task that was given back since start.
	expectDue := func(task *domain.Task, start time.Time, attempts, delay int) {
		t.Helper()
		wait := time.Duration(delay) * time.Second
		if due := f.visibleAt(t, task); due < start.Add(wait).Unix() || due > f.repo.now().Add(wait).Unix() {
			t.Fatalf("%s after %d attempts is due at %d, want %ds after %d", task.Command, attempts, due, delay, start.Unix())
		}
	}
	for i, delay := range want {
		task := f.claim(t, nacked)
		start := f.repo.now()
		returned, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{Backoff: true}, coretask.Limits{})
		if err != nil || returned.DelaySeconds != delay {
			t.Fatalf("nack after %d attempts: %+v, %v; want a delay of %ds", i+1, returned, err, delay)
		}
		expectDue(task, start, i+1, delay)

		held := f.claim(t, expired)
		f.expireLease(t, held)
		start = f.repo.now()
		f.claim(t, expired) // finds the lease expired
		expectDue(held, start, i+1, delay)
		f.skew += time.Hour
	}

	last := f.claim(t, nacked)
	if returned, err := f.repo.Nack(ctx, last.ID, countWorker, countTenant, coretask.Nack{Backoff: true, Reason: "boom"}, coretask.Limits{}); err != nil || !returned.DeadLettered || returned.DelaySeconds != 0 {
		t.Fatalf("nack after the last delivery: %+v, %v; want a dead letter", returned, err)
	}

	const plain = domain.Command("backoff-off")
	f.enqueue(t, plain, 5)
	if returned, err := f.repo.Nack(ctx, f.claim(t, plain).ID, countWorker, countTenant, coretask.Nack{}, coretask.Limits{}); err != nil || returned.DelaySeconds != 0 {
		t.Fatalf("nack without backoff: %+v, %v; want no delay", returned, err)
	}
	if f.claim(t, plain) == nil {
		t.Fatal("a nack without a delay did not make the task claimable at once")
	}
}

// visibleAt reads when the delayed task becomes claimable, in Unix seconds,
// from its entry in the delayed set.
func (f *countFixture) visibleAt(t *testing.T, task *domain.Task) int64 {
	t.Helper()
	lower, upper := PrefixDelayed(task.Command, task.TenantID)
	key, err := f.repo.findIndexEntry(lower, upper, task.ID)
	if err != nil || key == nil {
		t.Fatalf("delayed entry of %s: %q, %v", task.ID, key, err)
	}
	return int64(beUint64(key[len(lower):])) // #nosec G115 -- a Unix time
}
