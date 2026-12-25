package pebble

import (
	"context"
	"errors"
	"testing"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The requeue and the deletion of a task mark it as in flight before they look
// at it, so that no claim takes it meanwhile. They may find that there is
// nothing for them to do. Whatever made the task ready in between must still
// reach a claim, or the task waits until the next leader or the next start.

// TestHintPublishedInFlightReachesAClaim: a worker gives its task back while an
// administrator has it in flight.
func TestHintPublishedInFlightReachesAClaim(t *testing.T) {
	ctx := context.Background()
	limits := coretask.Limits{MaxAttempts: 5}
	for name, giveBack := range map[string]func(f *countFixture, id string) error{
		"nack": func(f *countFixture, id string) error {
			_, err := f.repo.Nack(ctx, id, countWorker, countTenant, coretask.Nack{}, limits)
			return err
		},
		"defer": func(f *countFixture, id string) error {
			_, err := f.repo.Defer(ctx, id, countWorker, countTenant, coretask.Deferral{}, limits)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCountFixture(t)
			const cmd = domain.Command("given-back-in-flight")
			held := f.claimNew(t, cmd)
			if !f.repo.tryReserve(held.ID) {
				t.Fatal("the task of a worker is in flight")
			}
			if err := giveBack(f, held.ID); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if early := f.claim(t, cmd); early != nil {
				t.Fatalf("a claim took %s although it is in flight", early.ID)
			}
			f.repo.release(held.ID)
			if again := f.claim(t, cmd); again == nil || again.ID != held.ID {
				t.Fatalf("claim once the task is free: %+v, want %s", again, held.ID)
			}
			if more := f.claim(t, cmd); more != nil {
				t.Fatalf("the task was handed out twice: %+v", more)
			}
		})
	}
}

// TestHintPoppedInFlightReachesAClaim: a claim that meets a ready task somebody
// has in flight leaves it for the next one.
func TestHintPoppedInFlightReachesAClaim(t *testing.T) {
	f := newCountFixture(t)
	const cmd = domain.Command("popped-in-flight")
	ready, later := f.enqueue(t, cmd, 5), f.enqueue(t, cmd, 5)
	if !f.repo.tryReserve(ready.ID) {
		t.Fatal("a ready task is in flight")
	}
	if got := f.claim(t, cmd); got == nil || got.ID != later.ID {
		t.Fatalf("claim next to a task in flight: %+v, want %s", got, later.ID)
	}
	f.repo.release(ready.ID)
	if got := f.claim(t, cmd); got == nil || got.ID != ready.ID {
		t.Fatalf("claim once the task is free: %+v, want %s", got, ready.ID)
	}
}

// TestHintPassedOverByARefillReachesAClaim: a queue too deep for its hints is
// refilled from the store. The refill leaves out a task somebody has in flight,
// and when it gets to the end of the queue it is the last one.
func TestHintPassedOverByARefillReachesAClaim(t *testing.T) {
	f := newCountFixture(t)
	f.repo.hintCap = 1
	const cmd = domain.Command("refilled-in-flight")
	first, busy, last := f.enqueue(t, cmd, 5), f.enqueue(t, cmd, 5), f.enqueue(t, cmd, 5)
	if !f.repo.tryReserve(busy.ID) {
		t.Fatal("a ready task is in flight")
	}
	for _, want := range []*domain.Task{first, last} {
		if got := f.claim(t, cmd); got == nil || got.ID != want.ID {
			t.Fatalf("claim next to a task in flight: %+v, want %s", got, want.ID)
		}
	}
	f.repo.release(busy.ID)
	if got := f.claim(t, cmd); got == nil || got.ID != busy.ID {
		t.Fatalf("claim once the task is free: %+v, want %s", got, busy.ID)
	}
}

// TestRebuildReplacesAKeptHint: a task is in flight on this node while another
// one leads for a time, hands the task out and takes it back. Its sequences are
// lower. The claim that gets the task afterwards must take it by the entry it has
// now, or that entry stays behind and is counted as a ready task.
func TestRebuildReplacesAKeptHint(t *testing.T) {
	f := newCountFixture(t)
	const cmd = domain.Command("kept-over-a-rebuild")
	f.db.RaiseSeq(100)
	task := f.enqueue(t, cmd, 5)
	if !f.repo.tryReserve(task.ID) {
		t.Fatal("a ready task is in flight")
	}
	if early := f.claim(t, cmd); early != nil {
		t.Fatalf("a claim took %s although it is in flight", early.ID)
	}
	lower, upper := PrefixPendingPrio(cmd, countTenant, 0)
	before, err := f.repo.findIndexEntry(lower, upper, task.ID)
	if err != nil || before == nil {
		t.Fatalf("ready entry: %q, %v", before, err)
	}
	b := f.db.Batch()
	defer b.Close()
	if err := errors.Join(b.Delete(before, nil), b.Set(KeyPending(cmd, countTenant, 0, 50, task.ID), nil, nil), f.db.CommitBatch(b)); err != nil {
		t.Fatal(err)
	}
	f.repo.dispatchMu.Lock()
	err = f.repo.rebuildLocked()
	f.repo.dispatchMu.Unlock()
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	f.repo.release(task.ID)
	if got := f.claim(t, cmd); got == nil || got.ID != task.ID {
		t.Fatalf("claim once the task is free: %+v, want %s", got, task.ID)
	}
	if entries := indexKeys(t, f.db, task.ID); len(entries) != 1 || entries[0] != string(KeyInprog(cmd, countTenant, task.ID)) {
		t.Fatalf("the claimed task has the entries %q", entries)
	}
}

// TestRefillLeavesAClaimItsOwnHint: a refill also passes over the tasks that
// other claims are taking. Their entries go with the commits of those claims, so
// a hint for one would only wake somebody for nothing.
func TestRefillLeavesAClaimItsOwnHint(t *testing.T) {
	f := newCountFixture(t)
	f.repo.hintCap = 1
	const cmd = domain.Command("refilled-while-claimed")
	taken, next := f.enqueue(t, cmd, 5), f.enqueue(t, cmd, 5)
	hint, ok := f.repo.popHint(context.Background(), cmd, countTenant, 0)
	if !ok || hint.id != taken.ID {
		t.Fatalf("popped %+v, want %s", hint, taken.ID)
	}
	if got := f.claim(t, cmd); got == nil || got.ID != next.ID {
		t.Fatalf("claim next to a task that is being claimed: %+v, want %s", got, next.ID)
	}
	f.repo.finishHint(cmd, countTenant, 0, hint, false)
	if ready := f.repo.readyPriorities(cmd, countTenant); ready != 0 {
		t.Fatalf("a hint is left at priorities %b although both tasks are taken", ready)
	}
}
