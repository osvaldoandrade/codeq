package pebble

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the store to ADR 0019: a waiting task is
// cancelled at once, and one that a worker holds ends as its worker settles it.

const (
	cancelReason = "order 4711 was withdrawn"
	secondReason = "asked again"
)

// cancelOf asks to cancel task, as somebody who may.
func cancelOf(task *domain.Task, reason string) coretask.Cancel {
	return coretask.Cancel{TaskID: task.ID, TenantID: task.TenantID, Command: task.Command, Reason: reason}
}

func (f *changeFixture) cancel(t *testing.T, task *domain.Task, reason string) coretask.Cancelled {
	t.Helper()
	cancelled, err := f.repo.CancelTask(context.Background(), cancelOf(task, reason))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	return cancelled
}

// heldAndCancelled is a task that countWorker holds and somebody has asked to
// cancel.
func (f *changeFixture) heldAndCancelled(t *testing.T, cmd domain.Command) *domain.Task {
	t.Helper()
	task := f.claimNew(t, cmd)
	if cancelled := f.cancel(t, task, cancelReason); cancelled.Ended {
		t.Fatalf("the cancel ended a task that a worker holds: %+v", cancelled.Task)
	}
	return f.stored(t, task.ID)
}

// cancelCounts are the numbers of one command that a cancel changes: how many of its
// tasks are ready, and its counters. These count for the whole process, so a test
// compares them with what they were before.
type cancelCounts struct{ ready, waiting, inProgress, ended float64 }

func cancelCountsOf(t *testing.T, db *DB, cmd domain.Command) cancelCounts {
	t.Helper()
	of := func(name, label, value string) float64 {
		return counterOf(t, name, map[string]string{"command": string(cmd), label: value})
	}
	var ready int64
	for ref, n := range db.waiting.queues() {
		if ref.cmd == refOf(cmd, ref.tenant).cmd {
			ready += n.Ready
		}
	}
	return cancelCounts{
		ready:      float64(ready),
		waiting:    of("codeq_task_cancelled_total", "phase", coretask.PhaseWaiting),
		inProgress: of("codeq_task_cancelled_total", "phase", coretask.PhaseInProgress),
		ended:      of("codeq_task_completed_total", "status", string(domain.StatusCancelled)),
	}
}

// expectCancelled checks that nothing is left of the task but its end: the body
// and the result say CANCELLED with the error want, it is retained and listed
// among the cancelled tasks, no queue has it, and no claim returns it.
func (f *changeFixture) expectCancelled(t *testing.T, id, want string) *domain.Task {
	t.Helper()
	task := f.stored(t, id)
	if task.Status != domain.StatusCancelled || task.Error != want || task.LastKnownLocation != domain.LocationNone || task.WorkerID != "" || task.LeaseUntil != "" {
		t.Fatalf("the task is %+v; want it CANCELLED with the error %q", task, want)
	}
	result, err := f.results.GetResult(context.Background(), id)
	if err != nil || result.Status != domain.StatusCancelled || result.Error != want || result.CompletedAt.IsZero() {
		t.Fatalf("the result is %+v, %v; want CANCELLED with the error %q", result, err, want)
	}
	if left := f.entries(t, changed{id: id, cmd: task.Command}); !slices.Equal(left, []string{"done"}) {
		t.Fatalf("the task has the entries %q; want the one of a finished task", left)
	}
	if _, leased := f.db.Leases.Get(id); leased {
		t.Fatal("the lease is left")
	}
	if len(retentionEntries(t, f.db, id)) == 0 {
		t.Fatal("the task is never cleaned up")
	}
	for _, state := range finishStates {
		if ids := f.listed(t, task.Command, state); slices.Contains(ids, id) != (state == domain.QueueStateCancelled) {
			t.Fatalf("state=%s lists %q", state, ids)
		}
	}
	checkFinishedIndex(t, f.db)
	f.skew += time.Hour // whatever it could have waited for is over
	if again := f.claim(t, task.Command); again != nil {
		t.Fatalf("a claim returned %+v", again)
	}
	if again := f.claimMany(t, task.Command); again != nil {
		t.Fatalf("a batch claim returned %+v", again)
	}
	return task
}

// TestCancelEndsAWaitingTask: ready or delayed, the task leaves its queue in the
// commit that ends it, and its deduplication key is free again. Nobody held it,
// so its log gets no attempt.
func TestCancelEndsAWaitingTask(t *testing.T) {
	ctx := context.Background()
	for name, delay := range map[string]time.Duration{"ready": 0, "delayed": time.Hour} {
		t.Run(name, func(t *testing.T) {
			f := newFinishFixture(t)
			cmd := domain.Command("cancel-waiting-" + name)
			create := func() *domain.Task {
				var visibleAt time.Time
				if delay > 0 {
					visibleAt = f.repo.now().Add(delay)
				}
				task, err := f.repo.Enqueue(ctx, cmd, `{}`, 4, "", 3, "", "channel-7", "", visibleAt, countTenant)
				if err != nil {
					t.Fatal(err)
				}
				return task
			}
			counts := cancelCountsOf(t, f.db, cmd)
			task := create()

			writes := 0
			f.db.onWrite = func() { writes++ }
			cancelled := f.cancel(t, task, cancelReason)
			if !cancelled.Ended || cancelled.Task.Status != domain.StatusCancelled || cancelled.Task.Error != cancelReason {
				t.Fatalf("cancel answered %+v of %+v", cancelled, cancelled.Task)
			}
			if writes != 1 {
				t.Fatalf("%d commits, want one", writes)
			}
			// Again: the same task, and nothing is written.
			if again := f.cancel(t, task, secondReason); again.Ended || again.Task.Status != domain.StatusCancelled || again.Task.Error != cancelReason {
				t.Fatalf("a repeated cancel answered %+v of %+v", again, again.Task)
			}
			if writes != 1 {
				t.Fatalf("a repeated cancel wrote %d times", writes-1)
			}
			f.db.onWrite = nil

			if ended := f.expectCancelled(t, task.ID, cancelReason); len(ended.AttemptLog) != 0 {
				t.Errorf("the log of a task that nobody held is %+v", ended.AttemptLog)
			}
			if got := delayedIn(f.repo, cmd, countTenant); got != 0 {
				t.Errorf("%d delayed tasks are counted, want none", got)
			}
			counts.waiting++
			counts.ended++
			if got := cancelCountsOf(t, f.db, cmd); got != counts {
				t.Errorf("the counts are %+v, want %+v", got, counts)
			}
			if stored(t, f.db, KeyDedupe(cmd, countTenant, "channel-7")) {
				t.Error("the deduplication key still points at the cancelled task")
			}
			if next := create(); next.ID == task.ID {
				t.Error("a create joined the cancelled task")
			}
		})
	}
}

// TestCancelLeavesOtherTasksAlone: the task is found among many in its bucket,
// and only it goes.
func TestCancelLeavesOtherTasksAlone(t *testing.T) {
	f := newFinishFixture(t)
	const cmd = domain.Command("cancel-one-of-many")
	var tasks []*domain.Task
	for range 5 {
		tasks = append(tasks, f.enqueue(t, cmd, 3))
	}
	f.cancel(t, tasks[2], cancelReason)
	for _, i := range []int{0, 1, 3, 4} {
		if got := f.claim(t, cmd); got == nil || got.ID != tasks[i].ID {
			t.Fatalf("claimed %+v, want task %d", got, i)
		}
	}
	if got := f.claim(t, cmd); got != nil {
		t.Fatalf("claimed %+v, want nothing", got)
	}
}

// TestCancelOfAHeldTaskIsARequest: the worker keeps the task and its lease, and
// hears of the request with every answer about the lease.
func TestCancelOfAHeldTaskIsARequest(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd = domain.Command("cancel-held")
	task := f.claimNew(t, cmd)
	if got, err := f.repo.Heartbeat(ctx, task.ID, countWorker, countTenant, 60); err != nil || got.CancelRequested {
		t.Fatalf("heartbeat before the cancel: %+v, %v", got, err)
	}
	if told, err := f.repo.Progress(ctx, task.ID, countWorker, countTenant, []byte(`{"step":1}`)); err != nil || told {
		t.Fatalf("progress before the cancel: %v, %v", told, err)
	}
	before := f.stored(t, task.ID)
	lease, _ := f.db.Leases.Get(task.ID)

	f.skew += time.Second
	cancelled := f.cancel(t, task, cancelReason)
	requested := f.stored(t, task.ID)
	if cancelled.Ended || requested.CancelRequestedAt == nil || !cancelled.Task.CancelRequestedAt.Equal(*requested.CancelRequestedAt) || requested.CancelReason != cancelReason {
		t.Fatalf("cancel answered %+v of %+v, stored %+v", cancelled, cancelled.Task, requested)
	}
	if !requested.UpdatedAt.Equal(*requested.CancelRequestedAt) {
		t.Errorf("updated at %s, cancelled at %s", requested.UpdatedAt, requested.CancelRequestedAt)
	}
	if now, _ := f.db.Leases.Get(task.ID); requested.Status != domain.StatusInProgress || requested.WorkerID != countWorker || requested.LeaseUntil != before.LeaseUntil || requested.Attempts != 1 || now != lease {
		t.Fatalf("the cancel changed the delivery:\n before %+v, %+v\n after  %+v, %+v", before, lease, requested, now)
	}

	// The request of the first caller stands.
	f.skew += time.Second
	if again := f.cancel(t, task, secondReason); again.Ended || again.Task.CancelReason != cancelReason || !again.Task.CancelRequestedAt.Equal(*requested.CancelRequestedAt) {
		t.Fatalf("a repeated cancel answered %+v of %+v", again, again.Task)
	}
	if got, err := f.repo.Heartbeat(ctx, task.ID, countWorker, countTenant, 60); err != nil || !got.CancelRequested {
		t.Fatalf("heartbeat after the cancel: %+v, %v", got, err)
	}
	if told, err := f.repo.Progress(ctx, task.ID, countWorker, countTenant, []byte(`{"step":2}`)); err != nil || !told {
		t.Fatalf("progress after the cancel: %v, %v", told, err)
	}
	if got := f.stored(t, task.ID); got.CancelReason != cancelReason || string(got.Progress) != `{"step":2}` {
		t.Fatalf("the worker's reports changed the request: %+v", got)
	}
}

// TestEveryEndOfACancelledDelivery: a delivery whose task somebody has asked to
// cancel ends the task, whatever the worker does. A result ends it as the result
// says, and everything else ends it CANCELLED.
func TestEveryEndOfACancelledDelivery(t *testing.T) {
	ctx := context.Background()
	const ownError = "stopped after 3 of 10 pages"
	limits := coretask.Limits{MaxAttempts: 5}
	// back ends the delivery without a result, and says what it returned.
	back := func(name string, end func(f *changeFixture, task *domain.Task) (coretask.Returned, error)) (string, func(*testing.T, *changeFixture, *domain.Task)) {
		return name, func(t *testing.T, f *changeFixture, task *domain.Task) {
			t.Helper()
			returned, err := end(f, task)
			if err != nil || !returned.Cancelled || returned.DeadLettered || returned.Deferred || returned.DelaySeconds != 0 {
				t.Fatalf("%s returned %+v, %v", name, returned, err)
			}
			if returned.Task.Status != domain.StatusCancelled || returned.Task.Error != cancelReason {
				t.Fatalf("%s returned the task %+v", name, returned.Task)
			}
		}
	}
	type end struct {
		run  func(t *testing.T, f *changeFixture, task *domain.Task)
		want string // the error of the cancelled task
		why  string // the error of the attempt, if it is another one
	}
	endings := map[string]end{
		"a CANCELLED result": {func(t *testing.T, f *changeFixture, task *domain.Task) {
			t.Helper()
			finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusCancelled)
		}, cancelReason, ""},
		"a CANCELLED result with an error of its own": {func(t *testing.T, f *changeFixture, task *domain.Task) {
			t.Helper()
			s := submissionBy(countWorker, countTenant, task.ID, domain.StatusCancelled)
			s.Result.Error = ownError
			if _, err := f.results.Finish(ctx, s); err != nil {
				t.Fatal(err)
			}
		}, ownError, ""},
		"the sweep of the reaper": {func(t *testing.T, f *changeFixture, task *domain.Task) {
			t.Helper()
			f.expireLease(t, task)
			if moved, err := f.reaper.sweepLeases(ctx); err != nil || moved != 1 {
				t.Fatalf("the sweep moved %d tasks, %v", moved, err)
			}
		}, cancelReason, ""},
		"the lease repair of a claim": {func(t *testing.T, f *changeFixture, task *domain.Task) {
			t.Helper()
			f.expireLease(t, task)
			if got := f.claim(t, task.Command); got != nil {
				t.Fatalf("the claim returned %+v", got)
			}
		}, cancelReason, ""},
	}
	for name, nack := range map[string]coretask.Nack{
		"a nack":                          {Reason: "boom"},
		"a nack with a delay":             {Reason: "boom", DelaySeconds: 5},
		"a nack that says do not retry":   {Reason: "boom", NotRetryable: true},
		"a nack without a word about why": {},
	} {
		name, run := back(name, func(f *changeFixture, task *domain.Task) (coretask.Returned, error) {
			return f.repo.Nack(ctx, task.ID, countWorker, countTenant, nack, limits)
		})
		endings[name] = end{run, cancelReason, nack.Reason}
	}
	name, run := back("a nack of the last delivery", func(f *changeFixture, task *domain.Task) (coretask.Returned, error) {
		return f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{Reason: "boom"}, coretask.Limits{MaxAttempts: 1})
	})
	endings[name] = end{run, cancelReason, "boom"}
	for name, reason := range map[string]string{"a defer": "", "a defer that says why": "no license is free"} {
		name, run := back(name, func(f *changeFixture, task *domain.Task) (coretask.Returned, error) {
			return f.repo.Defer(ctx, task.ID, countWorker, countTenant, coretask.Deferral{DelaySeconds: 30, Reason: reason}, limits)
		})
		endings[name] = end{run, cancelReason, reason}
	}
	name, run = back("a claim the server takes back", func(f *changeFixture, task *domain.Task) (coretask.Returned, error) {
		return f.repo.Release(ctx, task, limits)
	})
	endings[name] = end{run, cancelReason, coretask.ReasonUndelivered}

	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			f := newFinishFixture(t)
			var told []domain.ResultRecord
			tell := func(_ context.Context, task domain.Task, rec domain.ResultRecord) {
				if task.Status != domain.StatusCancelled || rec.TaskID != task.ID {
					t.Errorf("told of %+v with %+v", task, rec)
				}
				told = append(told, rec)
			}
			f.repo.SetDeadLetterCallback(tell)
			f.reaper.dlqCallback = tell

			cmd := domain.Command("cancel-ends-" + strings.ReplaceAll(name, " ", "-"))
			counts := cancelCountsOf(t, f.db, cmd)
			task := f.heldAndCancelled(t, cmd)
			commits := countWrites(f.db)
			end.run(t, f, task)

			if n := commits.Load(); n != 1 {
				t.Errorf("%d commits, want one", n)
			}
			ended := f.expectCancelled(t, task.ID, end.want)
			if log := ends(ended.AttemptLog); !slices.Equal(log, []attemptEnd{{1, domain.AttemptCancelled, cmp.Or(end.why, end.want)}}) || ended.AttemptLog[0].WorkerID != countWorker || !ended.AttemptLog[0].EndedAt.Equal(*ended.FinishedAt) {
				t.Errorf("the log is %+v; want the attempt of %s, cancelled", ended.AttemptLog, countWorker)
			}
			got := cancelCountsOf(t, f.db, cmd)
			if got.inProgress != counts.inProgress+1 || got.waiting != counts.waiting || got.ready != counts.ready {
				t.Errorf("the counts went from %+v to %+v, want one more cancelled in progress", counts, got)
			}
			if f.deadLettered(t, task) {
				t.Error("the task is in the dead-letter queue")
			}
			// Only the end of a lease has no request behind it that could tell
			// the producer.
			wantTold := 0
			if name == "the sweep of the reaper" || name == "the lease repair of a claim" {
				wantTold = 1
			}
			if len(told) != wantTold || wantTold == 1 && (told[0].Status != domain.StatusCancelled || told[0].Error != cancelReason) {
				t.Errorf("told of %+v, want %d", told, wantTold)
			}
		})
	}
}

// TestAWorkerThatIsDoneFinishesACancelledTask: the result is what happened, and
// the task still shows that somebody had asked to cancel it.
func TestAWorkerThatIsDoneFinishesACancelledTask(t *testing.T) {
	ctx := context.Background()
	for _, status := range []domain.TaskStatus{domain.StatusCompleted, domain.StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			f := newFinishFixture(t)
			cmd := domain.Command("cancel-late-" + string(status))
			counts := cancelCountsOf(t, f.db, cmd)
			task := f.heldAndCancelled(t, cmd)
			finishAs(t, f.results, countWorker, countTenant, task.ID, status)
			got := f.stored(t, task.ID)
			if got.Status != status || got.CancelRequestedAt == nil || got.CancelReason != cancelReason || got.Error == cancelReason {
				t.Fatalf("the task is %+v; want it %s with the request", got, status)
			}
			if after := cancelCountsOf(t, f.db, cmd); after != counts {
				t.Errorf("the counts went from %+v to %+v, want no cancelled task", counts, after)
			}
			if f.deadLettered(t, got) != (status == domain.StatusFailed) {
				t.Errorf("%s and dead-lettered: %v", status, f.deadLettered(t, got))
			}
			// It is over: a cancel comes too late, and changes nothing.
			if _, err := f.repo.CancelTask(ctx, cancelOf(task, secondReason)); !errors.Is(err, domain.ErrTaskAlreadyFinished) {
				t.Errorf("a cancel after the end: %v, want ErrTaskAlreadyFinished", err)
			}
			if after := f.stored(t, task.ID); after.Status != status || after.CancelReason != cancelReason {
				t.Errorf("a refused cancel changed the task: %+v", after)
			}
		})
	}
}

// TestRequeueForgetsACancel: an administrator who requeues a dead letter wants
// it to run, whatever was asked of the run that failed.
func TestRequeueForgetsACancel(t *testing.T) {
	f := newFinishFixture(t)
	const cmd = domain.Command("cancel-requeued")
	task := f.heldAndCancelled(t, cmd)
	finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusFailed)
	if _, err := f.repo.RequeueDLQTask(context.Background(), task.ID); err != nil {
		t.Fatalf("requeue: %v", err)
	}
	again := f.claim(t, cmd)
	if again == nil || again.ID != task.ID || again.CancelRequestedAt != nil || again.CancelReason != "" {
		t.Fatalf("claimed %+v; want the task without the old request", again)
	}
	f.deferTask(t, again, 0, coretask.Limits{})
	if got := f.stored(t, task.ID); got.Status != domain.StatusPending {
		t.Fatalf("the deferred task is %+v; want it waiting", got)
	}
}

// TestCancelledResultNeedsARequest: a worker cannot drop work that nobody has
// withdrawn, alone or in a batch.
func TestCancelledResultNeedsARequest(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd = domain.Command("cancel-unasked")
	asked, unasked := f.heldAndCancelled(t, cmd), f.claimNew(t, cmd)
	if _, err := f.results.Finish(ctx, submissionBy(countWorker, countTenant, unasked.ID, domain.StatusCancelled)); !errors.Is(err, domain.ErrCancelNotRequested) {
		t.Fatalf("finish: %v, want ErrCancelNotRequested", err)
	}
	// Who may not finish the task at all hears that first.
	if _, err := f.results.Finish(ctx, submissionBy(rivalWorker, countTenant, unasked.ID, domain.StatusCancelled)); !errors.Is(err, domain.ErrNotLeaseOwner) {
		t.Fatalf("finish by another worker: %v, want ErrNotLeaseOwner", err)
	}
	out := f.results.FinishMany(ctx, []coretask.Submission{
		submissionBy(countWorker, countTenant, unasked.ID, domain.StatusCancelled),
		submissionBy(countWorker, countTenant, asked.ID, domain.StatusCancelled),
	})
	if !errors.Is(out[0].Err, domain.ErrCancelNotRequested) || out[1].Err != nil {
		t.Fatalf("batch: %v, %v; want ErrCancelNotRequested and nil", out[0].Err, out[1].Err)
	}
	if got := f.stored(t, unasked.ID); got.Status != domain.StatusInProgress || got.WorkerID != countWorker || stored(t, f.db, KeyResult(unasked.ID)) {
		t.Fatalf("a refused result changed the task: %+v", got)
	}
	// The worker can still finish it. Left alone, it would come back when its
	// lease ends, and expectCancelled lets an hour pass.
	finishAs(t, f.results, countWorker, countTenant, unasked.ID, domain.StatusCompleted)
	f.expectCancelled(t, asked.ID, cancelReason)
}

// TestCancelNamesItsTask: a task of another tenant or another command is an
// unknown task, like one that does not exist, and stays as it is.
func TestCancelNamesItsTask(t *testing.T) {
	f := newFinishFixture(t)
	task := f.enqueue(t, "cancel-named", 3)
	for name, cancel := range map[string]coretask.Cancel{
		"no task":         {TaskID: "no-such-task", TenantID: countTenant, Command: task.Command},
		"another tenant":  {TaskID: task.ID, TenantID: "tenant-other", Command: task.Command},
		"another command": {TaskID: task.ID, TenantID: countTenant, Command: "other"},
	} {
		if _, err := f.repo.CancelTask(context.Background(), cancel); !errors.Is(err, domain.ErrTaskNotFound) {
			t.Errorf("%s: %v, want ErrTaskNotFound", name, err)
		}
	}
	if got := f.claim(t, task.Command); got == nil || got.ID != task.ID || got.CancelRequestedAt != nil {
		t.Fatalf("claimed %+v; want the task untouched", got)
	}
}

// TestCreateReturnsACancelledTask: a producer that repeats a create under the ID
// it chose, or with its idempotency key, learns that the task was cancelled. It
// does not run after all.
func TestCreateReturnsACancelledTask(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd = domain.Command("cancel-repeated-create")
	for name, create := range map[string]func() (*domain.Task, error){
		"by its ID": func() (*domain.Task, error) {
			return f.repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, "", "", "order-4711", time.Time{}, countTenant)
		},
		"by its idempotency key": func() (*domain.Task, error) {
			return f.repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, "key-4711", "", "", time.Time{}, countTenant)
		},
	} {
		task, err := create()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		f.cancel(t, task, cancelReason)
		again, err := create()
		if err != nil || again.ID != task.ID || again.Status != domain.StatusCancelled {
			t.Errorf("%s: %+v, %v; want the cancelled task", name, again, err)
		}
		f.expectCancelled(t, task.ID, cancelReason)
	}
}

// TestCancelOfAnAbsoluteTaskLeavesNothing: like an acknowledged task, one that
// ends CANCELLED goes at once, with its identity, so its ID can be used again.
func TestCancelOfAnAbsoluteTaskLeavesNothing(t *testing.T) {
	ctx := context.Background()
	const id, tenant = "logs-cancelled", "tenant-a"
	claim := func(t *testing.T, repo *TaskRepository) *domain.Task {
		t.Helper()
		task, ok, err := repo.Claim(ctx, absoluteTestWorker, []domain.Command{absoluteTestTopic}, 60, 100, 100, tenant)
		if err != nil || !ok || task.ID != id {
			t.Fatalf("claim: %+v, %v, %v", task, ok, err)
		}
		return task
	}
	request := func(t *testing.T, repo *TaskRepository, task *domain.Task) {
		t.Helper()
		if cancelled, err := repo.CancelTask(ctx, cancelOf(task, cancelReason)); err != nil || cancelled.Ended || cancelled.Task.CancelRequestedAt == nil {
			t.Fatalf("cancel of a held task: %+v, %v", cancelled, err)
		}
	}
	for name, tc := range map[string]struct {
		visible time.Duration
		end     func(t *testing.T, db *DB, repo *TaskRepository, results *ResultRepository, task *domain.Task) *domain.Task
	}{
		"while it is ready": {end: func(t *testing.T, _ *DB, repo *TaskRepository, _ *ResultRepository, task *domain.Task) *domain.Task {
			t.Helper()
			cancelled, err := repo.CancelTask(ctx, cancelOf(task, cancelReason))
			if err != nil || !cancelled.Ended {
				t.Fatalf("cancel: %+v, %v", cancelled, err)
			}
			return cancelled.Task
		}},
		"while it is delayed": {visible: 10 * time.Minute, end: func(t *testing.T, _ *DB, repo *TaskRepository, _ *ResultRepository, task *domain.Task) *domain.Task {
			t.Helper()
			cancelled, err := repo.CancelTask(ctx, cancelOf(task, cancelReason))
			if err != nil || !cancelled.Ended {
				t.Fatalf("cancel: %+v, %v", cancelled, err)
			}
			return cancelled.Task
		}},
		"by its worker": {end: func(t *testing.T, _ *DB, repo *TaskRepository, results *ResultRepository, task *domain.Task) *domain.Task {
			t.Helper()
			request(t, repo, claim(t, repo))
			finishAs(t, results, absoluteTestWorker, tenant, task.ID, domain.StatusCancelled)
			return nil
		}},
		"by a nack": {end: func(t *testing.T, _ *DB, repo *TaskRepository, _ *ResultRepository, task *domain.Task) *domain.Task {
			t.Helper()
			request(t, repo, claim(t, repo))
			returned, err := repo.Nack(ctx, task.ID, absoluteTestWorker, tenant, coretask.Nack{Reason: "boom"}, coretask.Limits{MaxAttempts: 100})
			if err != nil || !returned.Cancelled {
				t.Fatalf("nack: %+v, %v", returned, err)
			}
			return returned.Task
		}},
		"by the end of its lease": {end: func(t *testing.T, db *DB, repo *TaskRepository, _ *ResultRepository, task *domain.Task) *domain.Task {
			t.Helper()
			request(t, repo, claim(t, repo))
			expireLeaseOf(t, db, task.ID)
			repo.reconcile.interval = 0
			if again, ok, err := repo.Claim(ctx, absoluteTestWorker, []domain.Command{absoluteTestTopic}, 60, 100, 100, tenant); err != nil || ok {
				t.Fatalf("claimed %+v, %v", again, err)
			}
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			db, repo, results, clock := absoluteFixture(t)
			var visible time.Time
			if tc.visible > 0 {
				visible = time.Unix(0, clock.Load()).Add(tc.visible)
			}
			task := enqueueAbsolute(t, repo, clock, id, "", visible, 100)
			before := cancelCountsOf(t, db, absoluteTestTopic).ready
			if last := tc.end(t, db, repo, results, task); last != nil && (last.Status != domain.StatusCancelled || last.Error != cancelReason || last.WorkerID != "") {
				t.Fatalf("answered with %+v; want the cancelled task", last)
			}
			assertNoTrace(t, db, id)
			if n, err := db.absoluteCount(); err != nil || n != 0 {
				t.Fatalf("%d identities, %v; want none", n, err)
			}
			if got := delayedIn(repo, absoluteTestTopic, tenant); got != 0 {
				t.Errorf("%d delayed tasks are counted, want none", got)
			}
			if got := cancelCountsOf(t, db, absoluteTestTopic).ready; tc.visible == 0 && got != before-1 {
				t.Errorf("%v tasks were ready and now %v are, want one less", before, got)
			}
			if _, err := repo.CancelTask(ctx, cancelOf(task, cancelReason)); !errors.Is(err, domain.ErrTaskNotFound) {
				t.Errorf("a repeated cancel: %v, want ErrTaskNotFound", err)
			}
			if again := enqueueAbsolute(t, repo, clock, id, "", time.Time{}, 100); again.Status != domain.StatusPending {
				t.Errorf("published again: %+v", again)
			}
		})
	}
}

// TestCancelLeavesTheNextTaskOfAnIDAlone: a deadline retires its task without the
// locks of the cancel, so it can do that while the cancel is on its way. Then the ID
// is free, and the task that has it next is not the one to cancel.
func TestCancelLeavesTheNextTaskOfAnIDAlone(t *testing.T) {
	const id = "logs-replaced"
	_, repo, _, clock := absoluteFixture(t)
	seen := enqueueAbsolute(t, repo, clock, id, "", time.Time{}, 100)
	if _, err := repo.CancelTask(context.Background(), cancelOf(seen, cancelReason)); err != nil {
		t.Fatal(err)
	}
	clock.Add(int64(time.Second))
	next := enqueueAbsolute(t, repo, clock, id, "", time.Time{}, 100)
	if got, err := repo.cancelWaiting(context.Background(), seen, nil, cancelReason); !errors.Is(err, domain.ErrTaskNotFound) {
		t.Fatalf("cancel of the task before: %+v, %v; want ErrTaskNotFound", got, err)
	}
	if got := mustGet(t, repo, id); got.Status != domain.StatusPending || !got.CreatedAt.Equal(next.CreatedAt) {
		t.Fatalf("the next task is %+v; want it untouched", got)
	}
}

// TestCancelFollowsATaskThatMoves: a task can leave the place where the cancel
// saw it, before the cancel has the task to itself. The cancel looks again and
// ends it where it is then.
func TestCancelFollowsATaskThatMoves(t *testing.T) {
	ctx := context.Background()
	limits := coretask.Limits{MaxAttempts: 5}
	for name, tc := range map[string]struct {
		seen func(f *changeFixture, task *domain.Task) // where the cancel sees it
		move func(f *changeFixture, task *domain.Task) error
	}{
		"given back": {
			seen: func(*changeFixture, *domain.Task) {},
			move: func(f *changeFixture, task *domain.Task) error {
				_, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{}, limits)
				return err
			},
		},
		"given back with a delay": {
			seen: func(*changeFixture, *domain.Task) {},
			move: func(f *changeFixture, task *domain.Task) error {
				_, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{DelaySeconds: 5}, limits)
				return err
			},
		},
		"its delay is over": {
			seen: func(f *changeFixture, task *domain.Task) {
				f.deferTask(t, task, 5, limits)
				f.skew += 10 * time.Second
			},
			move: func(f *changeFixture, task *domain.Task) error {
				_, err := f.repo.moveDueDelayedForTenant(ctx, task.Command, 50, countTenant)
				return err
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFinishFixture(t)
			task := f.claimNew(t, "cancel-moving")
			tc.seen(f, task)
			// The cancel runs while the move is about to commit, so it sees
			// the task where it was and waits.
			var cancelled coretask.Cancelled
			moveErr, cancelErr := interleave(f.db, func() error { return tc.move(f, task) }, func() (err error) {
				cancelled, err = f.repo.CancelTask(ctx, cancelOf(task, cancelReason))
				return err
			})
			if moveErr != nil || cancelErr != nil || !cancelled.Ended {
				t.Fatalf("move: %v, cancel: %+v, %v; want it to end the task", moveErr, cancelled, cancelErr)
			}
			if ended := f.expectCancelled(t, task.ID, cancelReason); len(ended.AttemptLog) != 1 || ended.AttemptLog[0].Outcome == domain.AttemptCancelled {
				t.Errorf("the log is %+v; want only the attempt before the cancel", ended.AttemptLog)
			}
			if got := delayedIn(f.repo, task.Command, countTenant); got != 0 {
				t.Errorf("%d delayed tasks are counted, want none", got)
			}
		})
	}
}

// interleaveBeforeStripe is interleave with an earlier moment: first knows where
// the task id is and is about to take its stripe, so what it knows may be out of
// date once it has it.
func interleaveBeforeStripe(db *DB, id string, first, second func() error) (firstErr, secondErr error) {
	var opened atomic.Bool
	stripe := db.lockTask(id)
	open := func() bool {
		if !opened.CompareAndSwap(false, true) {
			return false
		}
		stripe.Unlock()
		return true
	}
	return interleaveAt(db, func(window func()) {
		secondWaits := db.stripes.onWait
		db.stripes.onWait = func() {
			if open() {
				window()
				return
			}
			secondWaits()
		}
	}, func() error {
		defer open() // first may have no use for the stripe
		return first()
	}, second)
}

// TestNoClaimTakesATaskThatIsBeingCancelled: the cancel looks for the entry of a
// waiting task before it locks the task. Meanwhile no claim takes it, or it could
// come back to the queue under another entry, which would stay there.
func TestNoClaimTakesATaskThatIsBeingCancelled(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd = domain.Command("cancel-against-claim")
	task := f.enqueue(t, cmd, 5)
	cancelErr, claimErr := interleaveBeforeStripe(f.db, task.ID, func() error {
		_, err := f.repo.CancelTask(ctx, cancelOf(task, cancelReason))
		return err
	}, func() error {
		claimed, ok, err := f.repo.Claim(ctx, countWorker, []domain.Command{cmd}, 60, 50, 5, countTenant)
		if ok {
			_, err = f.repo.Nack(ctx, claimed.ID, countWorker, countTenant, coretask.Nack{}, coretask.Limits{MaxAttempts: 5})
		}
		return err
	})
	if cancelErr != nil || claimErr != nil {
		t.Fatalf("cancel: %v, claim: %v", cancelErr, claimErr)
	}
	f.expectCancelled(t, task.ID, cancelReason)
}

// TestCancelAndSweepCountATaskOnce: the sweep has found the task due when the
// cancel comes. If both counted it, the queue would seem to have no delayed task
// while another one still waits, and no claim would look for it.
func TestCancelAndSweepCountATaskOnce(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd = domain.Command("cancel-against-sweep")
	due, later := f.claimNew(t, cmd), f.claimNew(t, cmd)
	f.deferTask(t, due, 5, coretask.Limits{})
	f.deferTask(t, later, 600, coretask.Limits{})
	f.skew += 10 * time.Second
	sweepErr, cancelErr := interleaveBeforeStripe(f.db, due.ID, func() error {
		_, err := f.repo.moveDueDelayedForTenant(ctx, cmd, 50, countTenant)
		return err
	}, func() error {
		_, err := f.repo.CancelTask(ctx, cancelOf(due, cancelReason))
		return err
	})
	if sweepErr != nil || cancelErr != nil {
		t.Fatalf("sweep: %v, cancel: %v", sweepErr, cancelErr)
	}
	if got := f.stored(t, due.ID); got.Status != domain.StatusCancelled {
		t.Fatalf("the task is %+v; want it cancelled", got)
	}
	f.skew += time.Hour
	if got := f.claim(t, cmd); got == nil || got.ID != later.ID {
		t.Fatalf("claimed %+v; want the other delayed task", got)
	}
}

// TestNoSweepBeforeADelayedTaskIsCountedOut: a claim looks for due tasks only in a
// queue that counts delayed ones. Here the last one leaves, and before whoever takes
// it out knows, a sweep finds the queue empty and the next one comes. If that one
// were counted out in its place, no claim would look for it when its time comes.
func TestNoSweepBeforeADelayedTaskIsCountedOut(t *testing.T) {
	ctx := context.Background()
	for name, takeOut := range map[string]func(f *changeFixture, task *domain.Task) error{
		"cancel": func(f *changeFixture, task *domain.Task) error {
			_, err := f.repo.CancelTask(ctx, cancelOf(task, cancelReason))
			return err
		},
		"delete": func(f *changeFixture, task *domain.Task) error { return f.repo.DeleteTask(ctx, task.ID) },
		"purge": func(f *changeFixture, task *domain.Task) error {
			// Of one task: a purge that may go on can take the next one as well.
			_, err := f.repo.PurgeQueue(ctx, task.Command, countTenant, domain.QueueStateDelayed, 1)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFinishFixture(t)
			replicator := &applyingReplicator{ambiguousAbsoluteReplicator: &ambiguousAbsoluteReplicator{db: f.db.Raw()}}
			f.db.AttachReplicator(replicator)
			cmd := domain.Command("last-delayed-" + name)
			create := func() *domain.Task {
				t.Helper()
				task, err := f.repo.Enqueue(ctx, cmd, `{}`, 4, "", 3, "", "", "", f.repo.now().Add(time.Hour), countTenant)
				if err != nil {
					t.Fatal(err)
				}
				return task
			}
			last := create()
			var next *domain.Task
			replicator.applied = func() {
				replicator.applied = nil
				if _, err := f.repo.moveDueDelayedForTenant(ctx, cmd, 50, countTenant); err != nil {
					t.Errorf("sweep: %v", err)
				}
				next = create()
			}
			if err := takeOut(f, last); err != nil || next == nil {
				t.Fatalf("%s: %v, next task: %+v", name, err, next)
			}
			f.skew += 2 * time.Hour
			if got := f.claim(t, cmd); got == nil || got.ID != next.ID {
				t.Fatalf("claimed %+v; want the next task", got)
			}
		})
	}
}

// TestCancelAndPurgeCountATaskOnce: both take a waiting task out of its queue.
// Whichever comes first does, in either order, and only that one counts it. The
// other finds no task, or a queue without it.
func TestCancelAndPurgeCountATaskOnce(t *testing.T) {
	ctx := context.Background()
	for state, delay := range map[domain.QueueState]time.Duration{domain.QueueStateReady: 0, domain.QueueStateDelayed: time.Hour} {
		for _, purgeFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, purge first: %v", state, purgeFirst), func(t *testing.T) {
				f := newFinishFixture(t)
				cmd := domain.Command(fmt.Sprintf("cancel-or-purge-%s-%v", state, purgeFirst))
				counts := cancelCountsOf(t, f.db, cmd)
				var visibleAt time.Time
				if delay > 0 {
					visibleAt = f.repo.now().Add(delay)
				}
				task, err := f.repo.Enqueue(ctx, cmd, `{}`, 4, "", 3, "", "", "", visibleAt, countTenant)
				if err != nil {
					t.Fatal(err)
				}
				purged := &domain.QueuePurge{}
				purge := func() (err error) {
					purged, err = f.repo.PurgeQueue(ctx, cmd, countTenant, state, 10)
					return err
				}
				var cancelled coretask.Cancelled
				cancel := func() (err error) {
					cancelled, err = f.repo.CancelTask(ctx, cancelOf(task, cancelReason))
					return err
				}
				if purgeFirst {
					purgeErr, cancelErr := interleave(f.db, purge, cancel)
					if purgeErr != nil || purged.Purged != 1 || !errors.Is(cancelErr, domain.ErrTaskNotFound) {
						t.Fatalf("purge: %+v, %v, cancel: %v; want the purge to have the task and the cancel to find none", purged, purgeErr, cancelErr)
					}
					requireGone(t, f.repo, task.ID)
				} else {
					cancelErr, purgeErr := interleave(f.db, cancel, purge)
					if cancelErr != nil || !cancelled.Ended || purgeErr != nil || purged.Purged != 0 {
						t.Fatalf("cancel: %+v, %v, purge: %+v, %v; want the cancel to have the task and the purge nothing", cancelled, cancelErr, purged, purgeErr)
					}
					f.expectCancelled(t, task.ID, cancelReason)
					counts.waiting++
					counts.ended++
				}
				if got := delayedIn(f.repo, cmd, countTenant); got != 0 {
					t.Errorf("%d delayed tasks are counted, want none", got)
				}
				if got := cancelCountsOf(t, f.db, cmd); got != counts {
					t.Errorf("the counts are %+v, want %+v", got, counts)
				}
			})
		}
	}
}

// TestACancelledTaskLeavesWithItsRetention: like any finished task it goes when
// its time is up, with its result and its entry in the finished index, whether it
// waited or a worker held it. The clock stands still: a task that ends in a later
// second than it was created in has two entries in the time index, and a cleanup
// leaves one of them to the reaper (finishedDue).
func TestACancelledTaskLeavesWithItsRetention(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	now := time.Now()
	f.repo.clock = func() time.Time { return now }
	f.results.clock = f.repo.clock
	later := func() time.Time { return now.Add(taskRetention + time.Hour) }
	for name, clean := range map[string]func() error{
		"cleanup by the tenant": func() error {
			_, err := f.repo.CleanupFinished(ctx, countTenant, 100, later())
			return err
		},
		"sweep of the reaper": func() error {
			f.reaper.now = later
			defer func() { f.reaper.now = f.repo.clock }()
			_, err := f.reaper.ttlSweep(ctx)
			return err
		},
	} {
		waited := f.enqueue(t, "cancel-retained", 3)
		f.cancel(t, waited, cancelReason)
		held := f.heldAndCancelled(t, "cancel-retained")
		finishAs(t, f.results, countWorker, countTenant, held.ID, domain.StatusCancelled)
		if err := clean(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, id := range []string{waited.ID, held.ID} {
			if stored(t, f.db, KeyTask(id)) || stored(t, f.db, KeyResult(id)) || len(retentionEntries(t, f.db, id)) != 0 {
				t.Errorf("%s left a part of the task %s", name, id)
			}
		}
		if entries := finishedEntries(t, f.db); len(entries) != 0 {
			t.Errorf("%s left the finished index %q", name, entries)
		}
	}
}

// TestACancelledTaskIsNeverDelivered: not through its ID either. A cancelled task
// with an absolute deadline is gone, so a new task can have its ID at once, under
// the same command or another one. That one is delivered once, to a worker that
// asks for its command, and leaves no entry behind in a queue.
func TestACancelledTaskIsNeverDelivered(t *testing.T) {
	ctx := context.Background()
	const id, tenant, other = "logs-again", "tenant-a", domain.Command("other")
	for name, create := range map[string]func(t *testing.T, repo *TaskRepository, clock *atomic.Int64) *domain.Task{
		"no new task": func(*testing.T, *TaskRepository, *atomic.Int64) *domain.Task { return nil },
		"a new task under its ID and command": func(t *testing.T, repo *TaskRepository, clock *atomic.Int64) *domain.Task {
			t.Helper()
			return enqueueAbsolute(t, repo, clock, id, "", time.Time{}, 100)
		},
		"a new task under its ID and another command": func(t *testing.T, repo *TaskRepository, _ *atomic.Int64) *domain.Task {
			t.Helper()
			task, err := repo.Enqueue(ctx, other, `{}`, 0, "", 3, "", "", id, time.Time{}, tenant)
			if err != nil {
				t.Fatal(err)
			}
			return task
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, repo, _, clock := absoluteFixture(t)
			cancelled := enqueueAbsolute(t, repo, clock, id, "", time.Time{}, 100)
			if _, err := repo.CancelTask(ctx, cancelOf(cancelled, cancelReason)); err != nil {
				t.Fatal(err)
			}
			created := create(t, repo, clock)
			for _, cmd := range []domain.Command{absoluteTestTopic, other} {
				deliveries := 0
				for range 3 {
					task, ok, err := repo.Claim(ctx, absoluteTestWorker, []domain.Command{cmd}, 60, 100, 100, tenant)
					if err != nil {
						t.Fatalf("claim of %s: %v", cmd, err)
					}
					if ok {
						deliveries++
						if task.Command != cmd {
							t.Errorf("a worker that asked for %s got a task of %s", cmd, task.Command)
						}
					}
				}
				want := 0
				if created != nil && created.Command == cmd {
					want = 1
				}
				if stats, err := repo.QueueStats(ctx, cmd, tenant); err != nil || deliveries != want || stats.Ready != 0 {
					t.Errorf("%s: %d deliveries, queue %+v, %v; want %d and nothing ready", cmd, deliveries, stats, err, want)
				}
			}
		})
	}
}
