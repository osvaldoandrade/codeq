package pebble

import (
	"context"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// popHint takes the oldest hint of a queue, as a claim without limits does, and
// leaves it in flight.
func (r *TaskRepository) popHint(ctx context.Context, cmd domain.Command, tenantID string, prio int) (pendingHint, bool) {
	view := &queueView{lim: dispatchLimits{queue: refOf(cmd, tenantID)}}
	h, ok := r.popHintWithinBudget(ctx, cmd, tenantID, prio, view, nil)
	r.leases.inFlight.cancel(h.place)
	return h.pendingHint, ok
}

// submissionBy is the result that workerID of tenant submits for the task id.
// The error of a FAILED one is failureText.
func submissionBy(workerID, tenant, id string, status domain.TaskStatus) coretask.Submission {
	s := coretask.Submission{WorkerID: workerID, TenantID: tenant, Result: domain.ResultRecord{
		TaskID: id, Status: status, Result: map[string]any{"task": id}, CompletedAt: time.Now(),
	}}
	if status == domain.StatusFailed {
		s.Result.Result, s.Result.Error = nil, failureText
	}
	return s
}

// finishAs ends the task id, which workerID of tenant holds, with status.
func finishAs(t *testing.T, results *ResultRepository, workerID, tenant, id string, status domain.TaskStatus) {
	t.Helper()
	if _, err := results.Finish(context.Background(), submissionBy(workerID, tenant, id, status)); err != nil {
		t.Fatalf("finish %s: %v", id, err)
	}
}

// expireLeaseOf makes the lease of the task id end in the past, as time does:
// in the task, which decides, and in the lease table. It writes past the hooks
// and the replicator of db.
func expireLeaseOf(t *testing.T, db *DB, id string) {
	t.Helper()
	body, err := db.Get(KeyTask(id))
	if err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	task, decoded := decodeTask(body)
	if !decoded {
		t.Fatalf("task %s does not decode", id)
	}
	task.LeaseUntil = time.Unix(1, 0).UTC().Format(time.RFC3339)
	if body, err = sonic.Marshal(task); err != nil {
		t.Fatalf("encode %s: %v", id, err)
	}
	if err := db.Raw().Set(KeyTask(id), body, pebbledb.NoSync); err != nil {
		t.Fatalf("write %s: %v", id, err)
	}
	db.Leases.Set(id, task.WorkerID, task.Command, task.TenantID, 1)
}
