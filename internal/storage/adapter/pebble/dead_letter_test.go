package pebble

import (
	"context"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0016: whatever makes a task FAILED writes its dead-letter entry.

const failureText = "the input has no rows"

// failureCase is one way to fail a task that its worker holds.
type failureCase struct {
	// retries reports that the task has deliveries left when it fails.
	retries bool
	fail    func(task *domain.Task)
	// failure is the error of the task afterwards, and reason the label of
	// the completion metric; empty when the store does not count this one.
	failure, reason string
}

// failures are the transitions to FAILED.
func (f *countFixture) failures(t *testing.T) map[string]failureCase {
	t.Helper()
	ctx := context.Background()
	results := NewResultRepository(f.db, time.UTC)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	nack := func(nack coretask.Nack) func(*domain.Task) {
		return func(task *domain.Task) {
			_, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, nack, coretask.Limits{})
			must(err)
		}
	}
	failed := func(task *domain.Task) domain.ResultRecord {
		return domain.ResultRecord{TaskID: task.ID, Status: domain.StatusFailed, Error: failureText}
	}
	return map[string]failureCase{
		"last delivery nacked":               {false, nack(coretask.Nack{Reason: failureText}), failureText, "MAX_ATTEMPTS"},
		"last delivery nacked, no reason":    {false, nack(coretask.Nack{}), "MAX_ATTEMPTS", "MAX_ATTEMPTS"},
		"nacked as not retryable":            {true, nack(coretask.Nack{NotRetryable: true, DelaySeconds: 60, Reason: failureText}), failureText, "NOT_RETRYABLE"},
		"nacked as not retryable, no reason": {true, nack(coretask.Nack{NotRetryable: true}), "NOT_RETRYABLE", "NOT_RETRYABLE"},
		"last lease expired, found by reaper": {false, func(task *domain.Task) {
			f.expireLease(task)
			_, err := f.reaper.sweepLeases(ctx)
			must(err)
		}, "LEASE_EXPIRED", "LEASE_EXPIRED"},
		"last lease expired, found by a claim": {false, func(task *domain.Task) {
			f.expireLease(task)
			f.claim(t, task.Command)
		}, "LEASE_EXPIRED", "LEASE_EXPIRED"},
		"deferred without deferrals left": {false, func(task *domain.Task) {
			// The bound of one is used up by the first defer.
			f.deferTask(t, task, 0, coretask.Limits{MaxDeferrals: 1})
			f.deferTask(t, f.claim(t, task.Command), 0, coretask.Limits{MaxDeferrals: 1})
		}, "MAX_DEFERRALS", "MAX_DEFERRALS"},
		"failed by its result": {true, func(task *domain.Task) {
			must(results.SaveResult(ctx, failed(task), task.Command, countTenant))
			must(results.UpdateTaskOnComplete(ctx, task.ID, task.Command, countTenant, domain.StatusFailed, failureText))
		}, failureText, ""},
		"failed by its result in a batch": {true, func(task *domain.Task) {
			must(results.SaveResult(ctx, failed(task), task.Command, countTenant))
			must(results.BatchUpdateTasksOnComplete(ctx, []domain.TaskCompleteUpdate{{ID: task.ID, Status: domain.StatusFailed, ErrorMsg: failureText}}))
		}, failureText, ""},
	}
}

// TestEveryFailedTaskIsDeadLettered: each transition to FAILED leaves a task
// that is listed in state=dlq and counted, and that both requeues return to
// ready as a new run, with no attempts, no error and no result.
func TestEveryFailedTaskIsDeadLettered(t *testing.T) {
	ctx := context.Background()
	f := newCountFixture(t)
	for name, tc := range f.failures(t) {
		t.Run(name, func(t *testing.T) {
			cmd := domain.Command(name)
			maxAttempts := 1
			if tc.retries {
				maxAttempts = 5
			}
			created := f.enqueue(t, cmd, maxAttempts)
			completed := map[string]string{"command": string(cmd), "status": "FAILED", "reason": tc.reason}

			requeues := map[string]func() error{
				"one task": func() error { _, err := f.repo.RequeueDLQTask(ctx, created.ID); return err },
				"the queue": func() error {
					out, err := f.repo.RequeueDLQ(ctx, cmd, countTenant, 10)
					if err == nil && (out.Requeued != 1 || out.Remaining) {
						t.Fatalf("bulk requeue: %+v, want the one task", out)
					}
					return err
				},
			}
			for by, requeue := range requeues {
				before := counterOf(t, "codeq_task_completed_total", completed)
				tc.fail(f.claim(t, cmd))

				dead := f.stored(t, created.ID)
				if dead.Status != domain.StatusFailed || dead.Error != tc.failure || dead.LastKnownLocation != domain.LocationDLQ || dead.WorkerID != "" || dead.LeaseUntil != "" {
					t.Fatalf("failed task %+v; want it FAILED with the error %q and no worker", dead, tc.failure)
				}
				if keys := indexKeys(t, f.db, created.ID); len(keys) != 1 || keys[0] != string(KeyDLQ(cmd, countTenant, created.ID)) {
					t.Fatalf("index entries %q; want the dead-letter entry only", keys)
				}
				page, err := f.repo.ListTasks(ctx, cmd, countTenant, domain.QueueStateDLQ, 10, "")
				if err != nil || len(page.Tasks) != 1 || page.Tasks[0].ID != created.ID {
					t.Fatalf("state=dlq lists %+v, %v; want the failed task", page, err)
				}
				if st, err := f.repo.QueueStats(ctx, cmd, countTenant); err != nil || st.DLQ != 1 || st.InProgress != 0 {
					t.Fatalf("stats %+v, %v; want one dead letter and nothing in progress", st, err)
				}
				if _, held := f.db.Leases.Get(created.ID); held {
					t.Fatal("the failed task still has a lease")
				}
				// The results service counts a failed result; the store
				// counts every other failure, by reason.
				if grew := counterOf(t, "codeq_task_completed_total", completed) - before; tc.reason != "" && grew != 1 {
					t.Fatalf("codeq_task_completed_total%v grew by %v, want 1", completed, grew)
				}

				if err := requeue(); err != nil {
					t.Fatalf("requeue %s: %v", by, err)
				}
				fresh := f.stored(t, created.ID)
				if fresh.Status != domain.StatusPending || fresh.Attempts != 0 || fresh.Deferrals != 0 || fresh.Error != "" || fresh.ResultKey != "" || stored(t, f.db, KeyResult(created.ID)) {
					t.Fatalf("after the requeue of %s the task is %+v; want a new run without a result", by, fresh)
				}
			}
		})
	}
}

// TestShardedBatchDeadLettersItsFailedResults: one batch of results that
// spans shards and mixes outcomes dead-letters exactly the failed ones.
func TestShardedBatchDeadLettersItsFailedResults(t *testing.T) {
	ctx := context.Background()
	taskShards, resultShards := make([]*TaskRepository, 3), make([]*ResultRepository, 3)
	for i := range taskShards {
		db := openTestDB(t)
		taskShards[i], resultShards[i] = NewTaskRepository(db, time.UTC, "fixed", 1, 5), NewResultRepository(db, time.UTC)
	}
	tasks, results := mustShardedTasks(taskShards), mustShardedResults(resultShards)
	const cmd, count = domain.Command("batch-results"), 12
	updates := make([]domain.TaskCompleteUpdate, count)
	for i := range updates {
		task := leasedTask(t, tasks, cmd, countTenant)
		updates[i] = domain.TaskCompleteUpdate{ID: task.ID, Status: domain.StatusCompleted}
		if i%2 == 0 {
			updates[i].Status, updates[i].ErrorMsg = domain.StatusFailed, failureText
		}
	}
	if err := results.BatchUpdateTasksOnComplete(ctx, updates); err != nil {
		t.Fatalf("batch: %v", err)
	}
	for i, u := range updates {
		got := mustGet(t, tasks, u.ID)
		entries := indexKeys(t, taskShards[tasks.shardOf(u.ID)].db, u.ID)
		if got.Status != u.Status || got.Error != u.ErrorMsg || (len(entries) == 1) != (u.Status == domain.StatusFailed) {
			t.Fatalf("item %d: %+v with entries %q; want %s", i, got, entries, u.Status)
		}
	}
	if st, err := tasks.QueueStats(ctx, cmd, countTenant); err != nil || st.DLQ != count/2 || st.InProgress != 0 {
		t.Fatalf("stats %+v, %v; want %d dead letters", st, err, count/2)
	}
}

// TestRetentionDropsTheDeadLetterEntry: an entry goes with the body it points
// at, so the dead-letter count of a queue does not keep growing with tasks
// nobody can list or requeue any more.
func TestRetentionDropsTheDeadLetterEntry(t *testing.T) {
	ctx := context.Background()
	for name, sweep := range map[string]func(f *countFixture) error{
		"the sweep of the reaper": func(f *countFixture) error { _, err := f.repo.CleanupExpired(ctx, 100, allDue()); return err },
		"a cleanup by the tenant": func(f *countFixture) error {
			_, err := f.repo.CleanupFinished(ctx, countTenant, 100, allDue())
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCountFixture(t)
			const cmd = domain.Command("retention")
			nacked, failed, waiting := f.enqueue(t, cmd, 1), f.enqueue(t, cmd, 1), f.enqueue(t, cmd, 1)
			if _, err := f.repo.Nack(ctx, f.claim(t, cmd).ID, countWorker, countTenant, coretask.Nack{}, coretask.Limits{}); err != nil {
				t.Fatal(err)
			}
			if err := NewResultRepository(f.db, time.UTC).UpdateTaskOnComplete(ctx, f.claim(t, cmd).ID, cmd, countTenant, domain.StatusFailed, failureText); err != nil {
				t.Fatal(err)
			}
			for _, task := range []*domain.Task{nacked, failed} {
				if !f.deadLettered(t, task) {
					t.Fatalf("setup: %s has no dead-letter entry", task.ID)
				}
			}

			if err := sweep(f); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			for _, task := range []*domain.Task{nacked, failed} {
				if stored(t, f.db, KeyTask(task.ID)) || len(indexKeys(t, f.db, task.ID)) != 0 {
					t.Fatalf("%s kept its body or an index entry: %q", task.ID, indexKeys(t, f.db, task.ID))
				}
			}
			if st, err := f.repo.QueueStats(ctx, cmd, countTenant); err != nil || st.DLQ != 0 || st.Ready != 1 {
				t.Fatalf("stats after retention %+v, %v; want no dead letters and the waiting task %s", st, err, waiting.ID)
			}
		})
	}
}
