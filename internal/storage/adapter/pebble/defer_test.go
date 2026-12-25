package pebble

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0016: a delivery the worker gives back unused is undone and counts as a
// deferral, up to a bound.

func (f *countFixture) deferTask(t *testing.T, task *domain.Task, delaySeconds int, limits coretask.Limits) coretask.Returned {
	t.Helper()
	returned, err := f.repo.Defer(context.Background(), task.ID, countWorker, countTenant, coretask.Deferral{DelaySeconds: delaySeconds}, limits)
	if err != nil {
		t.Fatalf("defer: %v", err)
	}
	return returned
}

// counterOf sums the series of a counter, or of a gauge, whose labels include
// want, as a scrape of the registry shows them.
func counterOf(t *testing.T, name string, want map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	total := 0.0
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, series := range family.GetMetric() {
			matched := 0
			for _, label := range series.GetLabel() {
				if value, wanted := want[label.GetName()]; wanted && value == label.GetValue() {
					matched++
				}
			}
			if matched == len(want) {
				total += series.GetCounter().GetValue() + series.GetGauge().GetValue()
			}
		}
	}
	return total
}

func deferredTotal(t *testing.T, cmd domain.Command) float64 {
	t.Helper()
	return counterOf(t, "codeq_task_deferred_total", map[string]string{"command": string(cmd)})
}

// TestDeferredTaskCompletesOnItsFirstAttempt: a task given back N times and
// then completed shows one attempt and N deferrals, with and without a delay,
// and every deferral is counted in the metric.
func TestDeferredTaskCompletesOnItsFirstAttempt(t *testing.T) {
	f := newCountFixture(t)
	const cmd, deferrals = domain.Command("defer-complete"), 7
	before := deferredTotal(t, cmd)
	created := f.enqueue(t, cmd, 1) // one delivery: a deferral that counted would end the task

	for i := range deferrals {
		task := f.claim(t, cmd)
		if task == nil || task.Attempts != 1 || task.Deferrals != i {
			t.Fatalf("delivery after %d deferrals: %+v; want attempts 1 and %d deferrals", i, task, i)
		}
		delay := i % 2 * 30
		returned := f.deferTask(t, task, delay, coretask.Limits{})
		if !returned.Deferred || returned.DeadLettered || returned.DelaySeconds != delay || returned.Deferrals() != i+1 {
			t.Fatalf("deferral %d: %+v", i+1, returned)
		}
		waiting := f.stored(t, created.ID)
		wantLocation := domain.LocationPending
		if delay > 0 {
			wantLocation = domain.LocationDelayed
			if early := f.claim(t, cmd); early != nil {
				t.Fatalf("the task was claimable before its delay of %ds: %+v", delay, early)
			}
			f.skew += time.Hour // the delay is over
		}
		if waiting.Status != domain.StatusPending || waiting.LastKnownLocation != wantLocation || waiting.Attempts != 0 ||
			waiting.Deferrals != i+1 || waiting.WorkerID != "" || waiting.LeaseUntil != "" || waiting.Error != "" {
			t.Fatalf("after deferral %d the task is %+v", i+1, waiting)
		}
	}

	last := f.claim(t, cmd)
	if last == nil || last.ID != created.ID {
		t.Fatalf("last claim: %+v", last)
	}
	finishAs(t, NewResultRepository(f.db, time.UTC), countWorker, countTenant, last.ID, domain.StatusCompleted)
	if done := f.stored(t, created.ID); done.Status != domain.StatusCompleted || done.Attempts != 1 || done.Deferrals != deferrals {
		t.Fatalf("completed task %+v; want attempts 1 and %d deferrals", done, deferrals)
	}
	if got := deferredTotal(t, cmd) - before; got != deferrals {
		t.Fatalf("codeq_task_deferred_total grew by %v, want %d", got, deferrals)
	}
}

// TestDeferPastTheBoundCountsAsADelivery: once the deferrals are used up a
// defer is a nack with the same delay, and the last delivery dead-letters the
// task with MAX_DEFERRALS. The bound is the task's own or the server's.
func TestDeferPastTheBoundCountsAsADelivery(t *testing.T) {
	const bound, maxAttempts = 2, 3
	for name, tc := range map[string]struct {
		own    int
		limits coretask.Limits
	}{
		"the task's own bound":    {own: bound, limits: coretask.Limits{MaxDeferrals: 1000}},
		"the bound of the server": {limits: coretask.Limits{MaxDeferrals: bound}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCountFixture(t)
			const cmd = domain.Command("defer-bound")
			before := deferredTotal(t, cmd)
			task, err := f.repo.Enqueue(domain.WithMaxDeferrals(context.Background(), tc.own), cmd, `{}`, 0, "", maxAttempts, "", "", "", time.Time{}, countTenant)
			if err != nil || task.MaxDeferrals != tc.own {
				t.Fatalf("enqueue: %+v, %v; want maxDeferrals %d", task, err, tc.own)
			}

			deliveries := 0
			var last coretask.Returned
			for claimed := f.claim(t, cmd); claimed != nil; claimed = f.claim(t, cmd) {
				deliveries++
				last = f.deferTask(t, claimed, 30, tc.limits)
				if want := deliveries <= bound; last.Deferred != want {
					t.Fatalf("defer %d: %+v, want deferred=%v", deliveries, last, want)
				}
				if !last.DeadLettered && last.DelaySeconds != 30 {
					t.Fatalf("defer %d applied a delay of %ds, want 30", deliveries, last.DelaySeconds)
				}
				f.skew += time.Hour
			}
			got := f.stored(t, task.ID)
			if deliveries != bound+maxAttempts || !last.DeadLettered || last.Deferrals() != bound {
				t.Fatalf("%d deliveries, last return %+v; want %d deliveries and a dead letter", deliveries, last, bound+maxAttempts)
			}
			if got.Status != domain.StatusFailed || got.Error != "MAX_DEFERRALS" || got.Attempts != maxAttempts || got.Deferrals != bound || !f.deadLettered(t, got) {
				t.Fatalf("task %+v; want it dead-lettered with MAX_DEFERRALS, attempts %d and %d deferrals", got, maxAttempts, bound)
			}
			if grew := deferredTotal(t, cmd) - before; grew != bound {
				t.Fatalf("codeq_task_deferred_total grew by %v, want %d: a defer that counted is no deferral", grew, bound)
			}

			// A requeue by an administrator is a new run: every delivery and
			// every deferral is available again.
			if _, err := f.repo.RequeueDLQTask(context.Background(), task.ID); err != nil {
				t.Fatalf("requeue: %v", err)
			}
			again := f.claim(t, cmd)
			if again == nil || again.Attempts != 1 || again.Deferrals != 0 || again.MaxDeferrals != tc.own {
				t.Fatalf("after the requeue the task is %+v; want a fresh run", again)
			}
			if returned := f.deferTask(t, again, 0, tc.limits); !returned.Deferred {
				t.Fatalf("first defer of the new run: %+v", returned)
			}
		})
	}
}

// TestDeferredTaskStillExpires: a deferral does not move the deadline of a
// task, whatever its delay.
func TestDeferredTaskStillExpires(t *testing.T) {
	ctx := context.Background()
	db, repo, _, clock := absoluteFixture(t)
	task := enqueueAbsolute(t, repo, clock, "abs-deferred", "", time.Time{}, 3)
	claimed, ok, err := repo.Claim(ctx, absoluteTestWorker, []domain.Command{absoluteTestTopic}, 60, 50, 3, "tenant-a")
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err := repo.Defer(ctx, claimed.ID, absoluteTestWorker, "tenant-a", coretask.Deferral{DelaySeconds: 7 * 24 * 3600}, coretask.Limits{}); err != nil {
		t.Fatalf("defer: %v", err)
	}
	waiting, err := repo.Get(ctx, task.ID)
	if err != nil || waiting.Deferrals != 1 || !waiting.ExpiresAt.Equal(*task.ExpiresAt) {
		t.Fatalf("deferred task %+v, %v; want its deadline unchanged at %v", waiting, err, task.ExpiresAt)
	}

	clock.Store(task.ExpiresAt.Add(time.Second).UnixNano())
	if _, err := repo.Get(ctx, task.ID); !errors.Is(err, domain.ErrTaskExpired) {
		t.Fatalf("read after the deadline: %v, want ErrTaskExpired", err)
	}
	if _, ok, err := repo.Claim(ctx, absoluteTestWorker, []domain.Command{absoluteTestTopic}, 60, 50, 3, "tenant-a"); err != nil || ok {
		t.Fatalf("claim after the deadline: ok=%v err=%v", ok, err)
	}
	if _, err := db.sweepAbsolute(ctx, 10); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if stored(t, db, KeyTask(task.ID)) {
		t.Fatal("the sweep left the body of an expired deferred task")
	}
}
