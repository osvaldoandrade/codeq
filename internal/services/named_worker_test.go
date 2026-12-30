package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestLeaseHolderOperationsNameTheirWorker: a lease belongs to a worker inside
// a tenant (ADR 0018 rule 2). Every operation on one refuses a call that does
// not say which worker acts, for a task that is held and for one that is not,
// and changes nothing.
func TestLeaseHolderOperationsNameTheirWorker(t *testing.T) {
	scheduler, results, stores, held := leasedServices(t)
	ctx := context.Background()
	waiting, err := scheduler.CreateTask(ctx, "waiting", `{}`, 0, "", 1, "", "", "", time.Time{}, 0, scopeTenantA)
	if err != nil {
		t.Fatal(err)
	}
	result := func(worker string) domain.SubmitResultRequest {
		return domain.SubmitResultRequest{WorkerID: worker, TenantID: scopeTenantA, Status: domain.StatusCompleted, Result: map[string]any{"ok": true}}
	}
	for _, task := range []*domain.Task{held, waiting} {
		before := taskSnapshot(t, scheduler, task.ID)
		for _, worker := range []string{"", " ", "\t\n"} {
			answers := schedulerLeaseCalls(scheduler, task.ID, worker, scopeTenantA)
			_, answers["result"] = results.Submit(ctx, task.ID, result(worker))
			batch, err := results.BatchSubmit(ctx, []domain.BatchSubmitItem{{TaskID: task.ID, SubmitResultRequest: result(worker)}})
			if err != nil || len(batch) != 1 || batch[0].Result != nil {
				t.Fatalf("batch as worker %q: %+v, %v", worker, batch, err)
			}
			answers["batch result"] = batch[0].Err
			if len(answers) != 7 {
				t.Fatalf("%d operations were tried, want the 7 of a lease holder", len(answers))
			}
			for op, err := range answers {
				if !errors.Is(err, errWorkerRequired) || !errors.Is(err, domain.ErrInvalidRequest) {
					t.Errorf("%s as worker %q: %v, want %v", op, worker, err, errWorkerRequired)
				}
			}
		}
		if after := taskSnapshot(t, scheduler, task.ID); after != before {
			t.Errorf("task changed:\n before %s\n after  %s", before, after)
		}
	}
	if calls := stores.events(t); len(calls) != 0 {
		t.Errorf("%d callbacks for refused calls", len(calls))
	}
	// A batch keeps the item of the worker that has a name.
	batch, err := results.BatchSubmit(ctx, []domain.BatchSubmitItem{
		{TaskID: waiting.ID, SubmitResultRequest: result("")},
		{TaskID: held.ID, SubmitResultRequest: result(scopeWorker)},
	})
	if err != nil || len(batch) != 2 || !errors.Is(batch[0].Err, errWorkerRequired) || batch[1].Err != nil {
		t.Fatalf("a mixed batch: %+v, %v", batch, err)
	}
}
