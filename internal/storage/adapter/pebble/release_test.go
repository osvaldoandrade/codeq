package pebble

import (
	"context"
	"errors"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0016: a claim the server could not hand to its worker is a deferral the
// server makes on the worker's behalf.

func (f *countFixture) release(t *testing.T, claimed *domain.Task, limits coretask.Limits) coretask.Returned {
	t.Helper()
	returned, err := f.repo.Release(context.Background(), claimed, limits)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	return returned
}

// TestReleaseUndoesTheClaim: the task shows no delivery and can be claimed at
// once, however it was claimed.
func TestReleaseUndoesTheClaim(t *testing.T) {
	f := newCountFixture(t)
	for name, take := range map[string]func(*testing.T, domain.Command) *domain.Task{"claim": f.claim, "claim many": f.claimMany} {
		cmd := domain.Command("release-" + name)
		created := f.enqueue(t, cmd, 1)
		returned := f.release(t, take(t, cmd), coretask.Limits{})
		if !returned.Deferred || returned.DeadLettered || returned.DelaySeconds != 0 || returned.Deferrals() != 1 {
			t.Fatalf("%s: release returned %+v", name, returned)
		}
		if waiting := f.stored(t, created.ID); waiting.Status != domain.StatusPending || waiting.LastKnownLocation != domain.LocationPending ||
			waiting.Attempts != 0 || waiting.Deferrals != 1 || waiting.WorkerID != "" || waiting.LeaseUntil != "" {
			t.Fatalf("%s: released task %+v", name, waiting)
		}
		if again := take(t, cmd); again == nil || again.ID != created.ID || again.Attempts != 1 {
			t.Fatalf("%s: claim after the release: %+v", name, again)
		}
	}
}

// TestReleaseLeavesALaterDeliveryAlone: a release that comes too late must not
// take the task away from whoever holds it now, not even when the same worker
// ID claimed it again.
func TestReleaseLeavesALaterDeliveryAlone(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		meanwhile func(t *testing.T, f *countFixture, claimed *domain.Task)
		want      error
	}{
		"nacked, claimed again": {func(t *testing.T, f *countFixture, claimed *domain.Task) {
			t.Helper()
			if _, err := f.repo.Nack(ctx, claimed.ID, countWorker, countTenant, coretask.Nack{}, coretask.Limits{}); err != nil {
				t.Fatalf("nack: %v", err)
			}
			f.claim(t, claimed.Command)
		}, domain.ErrNotLeaseOwner},
		"deferred, claimed again": {func(t *testing.T, f *countFixture, claimed *domain.Task) {
			t.Helper()
			f.deferTask(t, claimed, 0, coretask.Limits{})
			f.claim(t, claimed.Command)
		}, domain.ErrNotLeaseOwner},
		"its worker sent a heartbeat": {func(t *testing.T, f *countFixture, claimed *domain.Task) {
			t.Helper()
			if _, err := f.repo.Heartbeat(ctx, claimed.ID, countWorker, countTenant, 600); err != nil {
				t.Fatalf("heartbeat: %v", err)
			}
		}, domain.ErrNotLeaseOwner},
		"nacked": {func(t *testing.T, f *countFixture, claimed *domain.Task) {
			t.Helper()
			if _, err := f.repo.Nack(ctx, claimed.ID, countWorker, countTenant, coretask.Nack{}, coretask.Limits{}); err != nil {
				t.Fatalf("nack: %v", err)
			}
		}, domain.ErrTaskNotInProgress},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCountFixture(t)
			const cmd = domain.Command("release-late")
			created := f.enqueue(t, cmd, 5)
			claimed := f.claim(t, cmd)
			tc.meanwhile(t, f, claimed)
			before := *f.stored(t, created.ID)
			if returned, err := f.repo.Release(ctx, claimed, coretask.Limits{}); !errors.Is(err, tc.want) {
				t.Fatalf("late release: %+v, %v; want %v", returned, err, tc.want)
			}
			if after := f.stored(t, created.ID); after.Status != before.Status || after.WorkerID != before.WorkerID ||
				after.LeaseUntil != before.LeaseUntil || after.Attempts != before.Attempts || after.Deferrals != before.Deferrals {
				t.Fatalf("a late release changed the task:\n before %+v\n after  %+v", before, after)
			}
		})
	}
}

// TestReleaseIsBoundLikeADeferral: a worker that never receives its tasks
// cannot make them go round for ever.
func TestReleaseIsBoundLikeADeferral(t *testing.T) {
	f := newCountFixture(t)
	const cmd = domain.Command("release-bound")
	created := f.enqueue(t, cmd, 2)
	limits := coretask.Limits{MaxDeferrals: 1}
	var last coretask.Returned
	deliveries := 0
	for claimed := f.claim(t, cmd); claimed != nil; claimed = f.claim(t, cmd) {
		deliveries++
		last = f.release(t, claimed, limits)
	}
	if deliveries != 3 || !last.DeadLettered {
		t.Fatalf("%d deliveries, last release %+v; want one deferral, two attempts and a dead letter", deliveries, last)
	}
	if dead := f.stored(t, created.ID); dead.Error != coretask.ReasonMaxDeferrals || !f.deadLettered(t, dead) {
		t.Fatalf("task %+v; want it dead-lettered with MAX_DEFERRALS", dead)
	}
}

// TestReleaseOfAClosedStore: a release outlives its request, so it can meet a
// store that is shutting down. Pebble panics when it is read after its close.
func TestReleaseOfAClosedStore(t *testing.T) {
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := repo.Release(context.Background(), &domain.Task{ID: "t"}, coretask.Limits{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("release on a closed store: %v, want ErrClosed", err)
	}
}

// TestReleaseAcrossShards: a batch claim gathers tasks of several shards, and
// each one goes back to its own.
func TestReleaseAcrossShards(t *testing.T) {
	ctx := context.Background()
	const cmd, tasks = domain.Command("release-shards"), 12
	repo := newShardedDedupeRepo(t)
	for range tasks {
		if _, err := repo.Enqueue(ctx, cmd, `{}`, 0, "", 1, "", "", "", time.Time{}, countTenant); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	claimAll := func() []*domain.Task {
		t.Helper()
		claimed, err := repo.ClaimMany(ctx, countWorker, []domain.Command{cmd}, 60, tasks, 50, 3, countTenant)
		if err != nil || len(claimed) != tasks {
			t.Fatalf("claimed %d tasks, %v; want %d", len(claimed), err, tasks)
		}
		return claimed
	}
	for _, claimed := range claimAll() {
		if returned, err := repo.Release(ctx, claimed, coretask.Limits{}); err != nil || !returned.Deferred {
			t.Fatalf("release %s: %+v, %v", claimed.ID, returned, err)
		}
	}
	for _, again := range claimAll() {
		if again.Attempts != 1 || again.Deferrals != 1 {
			t.Fatalf("claimed after the release: %+v; want attempts 1 and one deferral", again)
		}
	}
}
