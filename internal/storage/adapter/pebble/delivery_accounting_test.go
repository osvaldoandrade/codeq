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
}

func newCountFixture(t *testing.T) *countFixture {
	t.Helper()
	f := &countFixture{db: openTestDB(t)}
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
	task, err := f.repo.Enqueue(context.Background(), cmd, `{}`, 0, "", maxAttempts, "", "", "", time.Time{}, countTenant)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return task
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
func (f *countFixture) expireLease(task *domain.Task) {
	f.db.Leases.Set(task.ID, task.WorkerID, task.Command, task.TenantID, 1)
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
			f.expireLease(task)
			if moved, err := f.reaper.sweepLeases(ctx); err != nil || moved != 1 {
				t.Fatalf("sweep moved %d, %v", moved, err)
			}
		}, "LEASE_EXPIRED"},
		"lease expired, found by a claim": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			f.expireLease(task)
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
