package pebble

import (
	"context"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The wait of a delivery starts when the task could be claimed: when it was
// created, when it came back, or when its delay was over, also if nobody looked
// at the queue then.
func TestTheWaitOfATaskStartsWhenItIsReady(t *testing.T) {
	ctx := context.Background()
	for name, claimWith := range map[string]func(*countFixture) func(*testing.T, domain.Command) *domain.Task{
		"alone": func(f *countFixture) func(*testing.T, domain.Command) *domain.Task { return f.claim },
		"batch": func(f *countFixture) func(*testing.T, domain.Command) *domain.Task { return f.claimMany },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCountFixture(t)
			now := time.Now().Truncate(time.Second)
			f.repo.clock = func() time.Time { return now }
			cmd := domain.Command("waits-" + name)
			waits := func() (float64, float64) {
				got, labels := metric.Process(t, "codeq_task_wait_seconds"), map[string]string{"command": string(cmd)}
				return got.Total("codeq_task_wait_seconds_count", labels), got.Total("codeq_task_wait_seconds_sum", labels)
			}
			nack := func(delay int) func(*domain.Task) error {
				return func(held *domain.Task) error {
					_, err := f.repo.Nack(ctx, held.ID, countWorker, countTenant, coretask.Nack{DelaySeconds: delay}, coretask.Limits{MaxAttempts: 10})
					return err
				}
			}
			held := &domain.Task{}
			for _, step := range []struct {
				name string
				// before happens, then the time passes, then the task is claimed.
				before func(held *domain.Task) error
				passes time.Duration
				want   float64
			}{
				{"created", func(*domain.Task) error { f.enqueue(t, cmd, 10); return nil }, 7 * time.Second, 7},
				{"nacked", nack(0), 3 * time.Second, 3},
				{"nacked with a delay", nack(20), 50 * time.Second, 30},
				{"claimed when the delay is over", nack(20), 20 * time.Second, 0},
				{"given back after a heartbeat", func(held *domain.Task) error {
					if _, err := f.repo.Heartbeat(ctx, held.ID, countWorker, countTenant, 60); err != nil {
						return err
					}
					now = now.Add(5 * time.Second)
					return nack(0)(held)
				}, 4 * time.Second, 4},
				{"before a clock that is behind", nack(0), -2 * time.Second, 0},
			} {
				if err := step.before(held); err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				now = now.Add(step.passes)
				countBefore, sumBefore := waits()
				if held = claimWith(f)(t, cmd); held == nil {
					t.Fatalf("%s: the task was not claimable", step.name)
				}
				if count, sum := waits(); count-countBefore != 1 || sum-sumBefore != step.want {
					t.Errorf("%s: %v waits of %vs were counted, want 1 of %vs", step.name, count-countBefore, sum-sumBefore, step.want)
				}
			}
		})
	}
}

// The task says itself when its delay was over. Its own time counts, not the one
// of the claim that found it due.
func TestADelayedTaskIsReadySinceItsTime(t *testing.T) {
	t.Parallel()
	f := newCountFixture(t)
	now := time.Now()
	f.repo.clock = func() time.Time { return now }
	due := now.Add(10 * time.Second)
	task, err := f.repo.Enqueue(context.Background(), "ready-since", `{}`, 0, "", 3, "", "", "", due, countTenant)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if moved, err := f.repo.moveDueDelayedForTenant(context.Background(), "ready-since", 10, countTenant); err != nil || moved != 1 {
		t.Fatalf("%d tasks moved, %v", moved, err)
	}
	ready, err := f.repo.Get(context.Background(), task.ID)
	if err != nil || !ready.UpdatedAt.Equal(due.Truncate(time.Second)) {
		t.Fatalf("the task was ready at %v, %v; its time was %v", ready.UpdatedAt, err, due)
	}
}
