package services

import (
	"context"
	"log/slog"
	"testing"
	"time"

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
	scheduler := NewSchedulerService(stores.tasks, nil, nil, time.UTC, clock, 60, 50, 3, "fixed", 1, 900)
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
	req := domain.SubmitResultRequest{Status: domain.StatusCompleted, WorkerID: scopeWorker, Result: map[string]any{"ok": true}}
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
