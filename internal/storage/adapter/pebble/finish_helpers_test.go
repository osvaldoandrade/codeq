package pebble

import (
	"context"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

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
