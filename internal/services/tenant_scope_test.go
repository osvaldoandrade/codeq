package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the services to ADR 0018: the tenant of the
// caller is part of every decision, and a task of another tenant answers as
// an unknown task does.

const (
	scopeTenantA = "tenant-a"
	scopeTenantB = "tenant-b"
	scopeWorker  = "worker-1"
)

// scopeServices is a scheduler and a results service over one Pebble store,
// with the scheduler's clock at clock().
func scopeServices(t *testing.T, clock func() time.Time) (SchedulerService, ResultsService) {
	t.Helper()
	stores := openPebbleStores(t)
	scheduler := NewSchedulerService(stores.tasks, nil, time.UTC, clock, 60, 50, 3, "fixed", 1, 900)
	results := NewResultsService(stores.results, &mockResultsUploader{}, nil, slog.Default(), time.Now, time.UTC)
	return scheduler, results
}

// finishedTask creates a task of tenant, leases it to scopeWorker and
// completes it with a result.
func finishedTask(t *testing.T, scheduler SchedulerService, results ResultsService, cmd domain.Command, tenant string) *domain.Task {
	t.Helper()
	ctx := context.Background()
	task, err := scheduler.CreateTask(ctx, cmd, `{}`, 0, "", 3, "", "", "", time.Time{}, 0, tenant)
	if err != nil {
		t.Fatalf("create for %s: %v", tenant, err)
	}
	if got, ok, err := scheduler.ClaimTask(ctx, scopeWorker, []domain.Command{cmd}, 60, 0, tenant); err != nil || !ok || got.ID != task.ID {
		t.Fatalf("claim for %s: %+v ok=%v err=%v", tenant, got, ok, err)
	}
	req := domain.SubmitResultRequest{Status: domain.StatusCompleted, WorkerID: scopeWorker, TenantID: tenant, Result: map[string]any{"ok": true}}
	if _, err := results.Submit(ctx, task.ID, req); err != nil {
		t.Fatalf("submit for %s: %v", tenant, err)
	}
	return task
}

func TestCleanupExpiredRemovesOnlyTheCallersFinishedTasks(t *testing.T) {
	// Retention entries are written a day ahead of the wall clock, so a
	// scheduler clock two days ahead finds them due without a future cutoff.
	scheduler, results := scopeServices(t, func() time.Time { return time.Now().Add(48 * time.Hour) })
	ctx := context.Background()
	mine := finishedTask(t, scheduler, results, "cleanup-a", scopeTenantA)
	theirs := finishedTask(t, scheduler, results, "cleanup-b", scopeTenantB)

	deleted, err := scheduler.CleanupExpired(ctx, scopeTenantA, 0, time.Time{})
	if err != nil || deleted != 1 {
		t.Fatalf("CleanupExpired(tenant A) = %d, %v; want 1", deleted, err)
	}
	if _, err := scheduler.GetTask(ctx, mine.ID); err == nil {
		t.Fatal("the caller's finished task is still stored")
	}
	if got, err := scheduler.GetTask(ctx, theirs.ID); err != nil || got.Status != domain.StatusCompleted {
		t.Fatalf("the other tenant's task = %+v, %v; want it untouched", got, err)
	}
	if rec, _, err := results.Get(ctx, theirs.ID); err != nil || rec == nil {
		t.Fatalf("the other tenant's result = %+v, %v; want it untouched", rec, err)
	}
}

// leasedServices is a scheduler and a results service over one store that
// record every result callback, with a task of tenant A leased to scopeWorker
// and carrying a webhook, so a wrongly accepted call would be visible.
func leasedServices(t *testing.T) (SchedulerService, ResultsService, *captureCallback, *domain.Task) {
	t.Helper()
	stores := openPebbleStores(t)
	cb := &captureCallback{}
	scheduler := NewSchedulerService(stores.tasks, cb, time.UTC, time.Now, 60, 50, 1, "fixed", 1, 900)
	results := NewResultsService(stores.results, &mockResultsUploader{}, cb, slog.Default(), time.Now, time.UTC)
	ctx := context.Background()
	if _, err := scheduler.CreateTask(ctx, "lease-scope", `{"secret":true}`, 0, "https://hook.example/a", 1, "", "", "", time.Time{}, 0, scopeTenantA); err != nil {
		t.Fatalf("create: %v", err)
	}
	task, ok, err := scheduler.ClaimTask(ctx, scopeWorker, []domain.Command{"lease-scope"}, 60, 0, scopeTenantA)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	return scheduler, results, cb, task
}

func taskSnapshot(t *testing.T, scheduler SchedulerService, id string) string {
	t.Helper()
	task, err := scheduler.GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	b, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// schedulerLeaseCalls runs the scheduler's lease-holder operations for taskID
// as worker of tenant. NackTask runs last: with one attempt allowed it would
// dead-letter a task it may touch.
func schedulerLeaseCalls(scheduler SchedulerService, taskID, worker, tenant string) map[string]error {
	ctx := context.Background()
	out := map[string]error{}
	_, out["heartbeat"] = scheduler.Heartbeat(ctx, taskID, worker, tenant, 600)
	_, out["progress"] = scheduler.ReportProgress(ctx, taskID, worker, tenant, json.RawMessage(`{"pct":99}`))
	_, out["abandon"] = scheduler.Abandon(ctx, taskID, worker, tenant)
	_, out["defer"] = scheduler.DeferTask(ctx, taskID, worker, tenant, 0, "busy")
	_, out["nack"] = scheduler.NackTask(ctx, taskID, worker, tenant, coretask.Nack{Reason: "boom"})
	return out
}

// TestLeaseHolderOperationsOfAnotherTenantAnswerAsUnknown: the same worker ID
// under another tenant gets, for every operation, the answer of a task that
// does not exist, changes nothing and triggers no callback (ADR 0018 rule 2).
func TestLeaseHolderOperationsOfAnotherTenantAnswerAsUnknown(t *testing.T) {
	scheduler, _, cb, task := leasedServices(t)
	before := taskSnapshot(t, scheduler, task.ID)

	unknown := schedulerLeaseCalls(scheduler, "no-such-task", scopeWorker, scopeTenantB)
	for _, tenant := range []string{scopeTenantB, "", "tenant-a-2"} {
		for op, err := range schedulerLeaseCalls(scheduler, task.ID, scopeWorker, tenant) {
			if !errors.Is(err, domain.ErrTaskNotFound) || err.Error() != unknown[op].Error() {
				t.Fatalf("%s as tenant %q: %v; want the answer of an unknown task (%v)", op, tenant, err, unknown[op])
			}
		}
	}
	if after := taskSnapshot(t, scheduler, task.ID); after != before {
		t.Fatalf("task changed:\n before %s\n after  %s", before, after)
	}
	if calls := cb.snapshot(); len(calls) != 0 {
		t.Fatalf("%d callbacks sent for refused calls", len(calls))
	}

	// The holder keeps its operations; with one attempt allowed its nack
	// dead-letters the task and sends the callback.
	if _, err := scheduler.Heartbeat(context.Background(), task.ID, scopeWorker, scopeTenantA, 600); err != nil {
		t.Fatalf("holder heartbeat: %v", err)
	}
	if returned, err := scheduler.NackTask(context.Background(), task.ID, scopeWorker, scopeTenantA, coretask.Nack{Reason: "boom"}); err != nil || !returned.DeadLettered {
		t.Fatalf("holder nack: dlq=%v err=%v", returned.DeadLettered, err)
	}
	if calls := cb.snapshot(); len(calls) != 1 || calls[0].task.ID != task.ID {
		t.Fatalf("callbacks after the holder's nack: %+v", calls)
	}
}

func TestNackTaskStillTellsOwnershipInsideTheTenant(t *testing.T) {
	scheduler, _, _, task := leasedServices(t)
	ctx := context.Background()
	if _, err := scheduler.NackTask(ctx, task.ID, "another-worker", scopeTenantA, coretask.Nack{Reason: "x"}); !errors.Is(err, domain.ErrNotLeaseOwner) {
		t.Fatalf("another worker of the tenant: %v, want ErrNotLeaseOwner", err)
	}
	if _, err := scheduler.Abandon(ctx, task.ID, scopeWorker, scopeTenantA); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	// Nobody holds the task now, so the status answers before the worker.
	for _, worker := range []string{scopeWorker, "another-worker"} {
		if _, err := scheduler.NackTask(ctx, task.ID, worker, scopeTenantA, coretask.Nack{Reason: "x"}); !errors.Is(err, domain.ErrTaskNotInProgress) {
			t.Fatalf("nack by %s of a task nobody holds: %v, want ErrTaskNotInProgress", worker, err)
		}
	}
	if _, err := scheduler.NackTask(ctx, task.ID, "", scopeTenantA, coretask.Nack{Reason: "x"}); !errors.Is(err, errWorkerRequired) {
		t.Fatalf("empty worker: %v", err)
	}
}

// nackingRepo is a task repository that can only nack, and fails with err. Any
// other call panics.
type nackingRepo struct {
	repository.TaskRepository
	err error
}

func (r *nackingRepo) Nack(context.Context, string, string, string, coretask.Nack, coretask.Limits) (coretask.Returned, error) {
	return coretask.Returned{}, r.err
}

// TestNackTaskLeavesTheDecisionToTheRepository: the scheduler reads nothing
// itself. The repository compares the tenant before the deadline, so an expired
// task of another tenant is not found, and to the tenant that owns it an
// expired task is not found either.
func TestNackTaskLeavesTheDecisionToTheRepository(t *testing.T) {
	failed := errors.New("read failed")
	for _, tc := range []struct{ answer, want error }{
		{domain.ErrTaskNotFound, domain.ErrTaskNotFound},
		{fmt.Errorf("read: %w", domain.ErrTaskExpired), domain.ErrTaskNotFound},
		{failed, failed},
	} {
		scheduler := NewSchedulerService(&nackingRepo{err: tc.answer}, nil, time.UTC, time.Now, 60, 50, 3, "fixed", 1, 900)
		if returned, err := scheduler.NackTask(context.Background(), "t", scopeWorker, scopeTenantB, coretask.Nack{Reason: "x"}); !errors.Is(err, tc.want) || returned.Task != nil {
			t.Errorf("the repository answers %v: %+v, %v; want %v", tc.answer, returned, err, tc.want)
		}
	}
}

// TestResultOfAnotherTenantAnswersAsUnknown: a result is accepted only from
// the lease holder's tenant, in the single and in the batch submission.
func TestResultOfAnotherTenantAnswersAsUnknown(t *testing.T) {
	scheduler, results, cb, task := leasedServices(t)
	ctx := context.Background()
	before := taskSnapshot(t, scheduler, task.ID)
	result := func(tenant string) domain.SubmitResultRequest {
		return domain.SubmitResultRequest{WorkerID: scopeWorker, TenantID: tenant, Status: domain.StatusCompleted, Result: map[string]any{"by": tenant}}
	}

	_, unknown := results.Submit(ctx, "no-such-task", result(scopeTenantB))
	for _, tenant := range []string{scopeTenantB, "", "tenant-a-2"} {
		if rec, err := results.Submit(ctx, task.ID, result(tenant)); rec != nil || err == nil || err.Error() != unknown.Error() {
			t.Fatalf("submit as tenant %q: %+v, %v; want %v", tenant, rec, err, unknown)
		}
		batch, err := results.BatchSubmit(ctx, []domain.BatchSubmitItem{
			{TaskID: task.ID, SubmitResultRequest: result(tenant)},
			{TaskID: "no-such-task", SubmitResultRequest: result(tenant)},
		})
		if err != nil || len(batch) != 2 {
			t.Fatalf("batch as tenant %q: %+v, %v", tenant, batch, err)
		}
		if batch[0].Result != nil || !errors.Is(batch[0].Err, domain.ErrTaskNotFound) || batch[0].Err.Error() != unknown.Error() || batch[1].Err.Error() != unknown.Error() {
			t.Fatalf("batch as tenant %q: foreign item %+v, unknown item %+v; want the same answer", tenant, batch[0], batch[1])
		}
	}
	if after := taskSnapshot(t, scheduler, task.ID); after != before {
		t.Fatalf("task changed:\n before %s\n after  %s", before, after)
	}
	if rec, _, err := results.Get(ctx, task.ID); rec != nil || err == nil {
		t.Fatalf("a result was stored: %+v, %v", rec, err)
	}
	if calls := cb.snapshot(); len(calls) != 0 {
		t.Fatalf("%d callbacks sent for refused results", len(calls))
	}

	// The holder's own result is accepted, alone and in a batch.
	batch, err := results.BatchSubmit(ctx, []domain.BatchSubmitItem{{TaskID: task.ID, SubmitResultRequest: result(scopeTenantA)}})
	if err != nil || len(batch) != 1 || batch[0].Err != nil || batch[0].Result == nil {
		t.Fatalf("holder batch: %+v, %v", batch, err)
	}
	if calls := cb.snapshot(); len(calls) != 1 {
		t.Fatalf("callbacks after the holder's result: %d", len(calls))
	}
}
