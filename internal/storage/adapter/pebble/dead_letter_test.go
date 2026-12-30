package pebble

import (
	"context"
	"reflect"
	"slices"
	"sync/atomic"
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
	return map[string]failureCase{
		"last delivery nacked":               {false, nack(coretask.Nack{Reason: failureText}), failureText, "MAX_ATTEMPTS"},
		"last delivery nacked, no reason":    {false, nack(coretask.Nack{}), "MAX_ATTEMPTS", "MAX_ATTEMPTS"},
		"nacked as not retryable":            {true, nack(coretask.Nack{NotRetryable: true, DelaySeconds: 60, Reason: failureText}), failureText, "NOT_RETRYABLE"},
		"nacked as not retryable, no reason": {true, nack(coretask.Nack{NotRetryable: true}), "NOT_RETRYABLE", "NOT_RETRYABLE"},
		"last lease expired, found by reaper": {false, func(task *domain.Task) {
			f.expireLease(t, task)
			_, err := f.reaper.sweepLeases(ctx)
			must(err)
		}, "LEASE_EXPIRED", "LEASE_EXPIRED"},
		"last lease expired, found by a claim": {false, func(task *domain.Task) {
			f.expireLease(t, task)
			f.claim(t, task.Command)
		}, "LEASE_EXPIRED", "LEASE_EXPIRED"},
		"deferred without deferrals left": {false, func(task *domain.Task) {
			// The bound of one is used up by the first defer.
			f.deferTask(t, task, 0, coretask.Limits{MaxDeferrals: 1})
			f.deferTask(t, f.claim(t, task.Command), 0, coretask.Limits{MaxDeferrals: 1})
		}, "MAX_DEFERRALS", "MAX_DEFERRALS"},
		"failed by its result": {true, func(task *domain.Task) {
			finishAs(t, results, countWorker, countTenant, task.ID, domain.StatusFailed)
		}, failureText, ""},
		"failed by its result in a batch": {true, func(task *domain.Task) {
			other := f.claimNew(t, task.Command+"-other")
			for _, finished := range results.FinishMany(ctx, []coretask.Submission{
				submissionBy(countWorker, countTenant, other.ID, domain.StatusCompleted),
				submissionBy(countWorker, countTenant, task.ID, domain.StatusFailed),
			}) {
				must(finished.Err)
			}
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
				if keys := indexKeys(t, f.db, created.ID); !slices.Equal(keys, []string{string(KeyDLQ(cmd, countTenant, created.ID)), string(doneKey(dead))}) {
					t.Fatalf("index entries %q; want the dead-letter entry and the one of the finished index", keys)
				}
				page, err := f.repo.ListTasks(ctx, cmd, countTenant, domain.QueueStateDLQ, nil, 10, "")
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

// leaseFinders are what notices that a lease ran out.
var leaseFinders = []change{sweepIt, claimIt, claimManyIt}

// onDeadLetter gives the reaper and the claims of f the callback fn, as the
// server does.
func (f *changeFixture) onDeadLetter(fn DeadLetterCallback) {
	f.repo.SetDeadLetterCallback(fn)
	f.reaper.dlqCallback = fn
}

// expiredDelivery is a new task of cmd whose first lease has run out.
func (f *changeFixture) expiredDelivery(t *testing.T, cmd domain.Command, maxAttempts int) changed {
	t.Helper()
	created := f.enqueue(t, cmd, maxAttempts)
	if held := f.claim(t, cmd); held == nil || held.ID != created.ID {
		t.Fatalf("claimed %+v, want %s", held, created.ID)
	}
	f.expireLease(t, created)
	return changed{id: created.ID, cmd: cmd}
}

// TestExpiredLastLeaseIsReported: a task whose last lease ran out is reported
// with the same record whoever finds it, the reaper or a claim. The report
// comes after the commit and outside the stripe of the task, so the callback may
// change the task. One that has deliveries left is not reported (#762).
func TestExpiredLastLeaseIsReported(t *testing.T) {
	for _, find := range leaseFinders {
		t.Run(find.name, func(t *testing.T) {
			f := newChangeFixture(t)
			var tasks []domain.Task
			var records []domain.ResultRecord
			f.onDeadLetter(func(_ context.Context, task domain.Task, record domain.ResultRecord) {
				tasks, records = append(tasks, task), append(records, record)
				if !f.deadLettered(t, &task) {
					t.Error("the report came before the commit")
				}
				// Nothing else runs here, so a taken stripe is the reporter's.
				stripe := &f.db.stripes.mu[f.db.stripes.of(task.ID)]
				if !stripe.TryLock() {
					t.Error("the report came inside the stripe of the task")
					return
				}
				stripe.Unlock()
			})

			retried := f.expiredDelivery(t, "deliveries-left", 2)
			if err := find.run(f, retried); err != nil {
				t.Fatal(err)
			}
			if got := f.stored(t, retried.id); got.Status == domain.StatusFailed || len(records) != 0 {
				t.Fatalf("a task with deliveries left is %+v and was reported: %+v", got, records)
			}

			last := f.expiredDelivery(t, "last-delivery", 1)
			if err := find.run(f, last); err != nil {
				t.Fatal(err)
			}
			dead := f.stored(t, last.id)
			if len(records) != 1 || dead.Status != domain.StatusFailed {
				t.Fatalf("the task is %+v and the reports are %+v; want it FAILED and one report", dead, records)
			}
			want := domain.ResultRecord{TaskID: dead.ID, Status: domain.StatusFailed, Error: coretask.ReasonLeaseExpired, CompletedAt: tasks[0].UpdatedAt}
			if tasks[0].ID != dead.ID || tasks[0].Status != dead.Status || tasks[0].Error != dead.Error || !tasks[0].UpdatedAt.Equal(dead.UpdatedAt) || !reflect.DeepEqual(records[0], want) {
				t.Fatalf("reported %+v of %+v; want %+v of %+v", records[0], tasks[0], want, dead)
			}
		})
	}
}

// TestExpiredLastLeaseIsReportedOnce: two that find the same expired lease at
// the same moment send one report.
func TestExpiredLastLeaseIsReportedOnce(t *testing.T) {
	f := newChangeFixture(t)
	var reports atomic.Int32
	f.onDeadLetter(func(context.Context, domain.Task, domain.ResultRecord) { reports.Add(1) })
	for _, first := range leaseFinders {
		for _, second := range leaseFinders {
			task := f.expiredDelivery(t, domain.Command("found-twice"), 1)
			reports.Store(0)
			firstErr, secondErr := interleave(f.db, func() error { return first.run(f, task) }, func() error { return second.run(f, task) })
			if firstErr != nil || secondErr != nil || reports.Load() != 1 {
				t.Errorf("%s: %v, %s in its window: %v, %d reports; want one", first.name, firstErr, second.name, secondErr, reports.Load())
			}
		}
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
	submissions := make([]coretask.Submission, count)
	for i := range submissions {
		status := domain.StatusCompleted
		if i%2 == 0 {
			status = domain.StatusFailed
		}
		submissions[i] = submissionBy(scopeWorker, countTenant, leasedTask(t, tasks, cmd, countTenant).ID, status)
	}
	for i, finished := range results.FinishMany(ctx, submissions) {
		want := submissions[i].Result
		if finished.Err != nil || finished.Task.ID != want.TaskID {
			t.Fatalf("item %d: %+v; want task %s", i, finished, want.TaskID)
		}
		got := mustGet(t, tasks, want.TaskID)
		entries := indexKeys(t, taskShards[tasks.shardOf(want.TaskID)].db, want.TaskID)
		if got.Status != want.Status || got.Error != want.Error || slices.Contains(entries, string(KeyDLQ(cmd, countTenant, want.TaskID))) != (want.Status == domain.StatusFailed) {
			t.Fatalf("item %d: %+v with entries %q; want %s", i, got, entries, want.Status)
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
		"the sweep of the reaper": func(f *countFixture) error {
			f.reaper.now = allDue
			_, err := f.reaper.retentionSweep(ctx)
			return err
		},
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
			finishAs(t, NewResultRepository(f.db, time.UTC), countWorker, countTenant, f.claim(t, cmd).ID, domain.StatusFailed)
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
