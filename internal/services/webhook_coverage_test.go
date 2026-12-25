package services

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// captureCallback records every Send invocation so tests can assert
// webhook coverage across terminal paths (Submit, BatchSubmit, Nack→DLQ,
// reaper→DLQ).
type captureCallback struct {
	mu    sync.Mutex
	calls []captureEntry
}

type captureEntry struct {
	task domain.Task
	rec  domain.ResultRecord
}

func (c *captureCallback) Send(ctx context.Context, task domain.Task, rec domain.ResultRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, captureEntry{task: task, rec: rec})
}

func (c *captureCallback) snapshot() []captureEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]captureEntry, len(c.calls))
	copy(out, c.calls)
	return out
}

func TestBatchSubmitFiresCallbackPerItem(t *testing.T) {
	stores := openPebbleStores(t)
	taskRepo := stores.tasks
	t1, _ := taskRepo.Enqueue(context.Background(), domain.CmdGenerateMaster, `{"k":1}`, 0, "https://hook.example/1", 5, "", "", "", time.Time{}, "")
	t2, _ := taskRepo.Enqueue(context.Background(), domain.CmdGenerateMaster, `{"k":2}`, 0, "https://hook.example/2", 5, "", "", "", time.Time{}, "")
	cmds := []domain.Command{domain.CmdGenerateMaster}
	_, _, _ = taskRepo.Claim(context.Background(), "w1", cmds, 30, 1, 5, "")
	_, _, _ = taskRepo.Claim(context.Background(), "w1", cmds, 30, 1, 5, "")

	resultRepo := stores.results
	cb := &captureCallback{}
	svc := NewResultsService(resultRepo, &mockResultsUploader{}, cb, slog.Default(), time.Now, time.UTC)

	items := []domain.BatchSubmitItem{
		{TaskID: t1.ID, SubmitResultRequest: domain.SubmitResultRequest{WorkerID: "w1", Status: domain.StatusCompleted, Result: map[string]any{"ok": true}}},
		{TaskID: t2.ID, SubmitResultRequest: domain.SubmitResultRequest{WorkerID: "w1", Status: domain.StatusFailed, Error: "boom"}},
	}
	if _, err := svc.BatchSubmit(context.Background(), items); err != nil {
		t.Fatalf("BatchSubmit: %v", err)
	}

	got := cb.snapshot()
	if len(got) != 2 {
		t.Fatalf("expected 2 callback calls, got %d", len(got))
	}
	seen := map[string]domain.TaskStatus{}
	for _, e := range got {
		seen[e.task.ID] = e.rec.Status
	}
	if seen[t1.ID] != domain.StatusCompleted {
		t.Errorf("t1 status: want COMPLETED, got %s", seen[t1.ID])
	}
	if seen[t2.ID] != domain.StatusFailed {
		t.Errorf("t2 status: want FAILED, got %s", seen[t2.ID])
	}
}

func TestNackTerminalFiresCallback(t *testing.T) {
	stores := openPebbleStores(t)
	taskRepo := stores.tasks
	mockSubRepo := &mockSubscriptionRepo{}
	notifier := NewNotifierService(mockSubRepo, nil, "test-secret", 5, nil, ratelimit.Bucket{}, nil)
	cb := &captureCallback{}
	// maxAttemptsDefault=1 so the first Nack lands the task in DLQ.
	svc := NewSchedulerService(taskRepo, notifier, cb, time.UTC, time.Now, 60, 50, 1, "exp_full_jitter", 5, 900)

	created, err := svc.CreateTask(context.Background(), domain.CmdGenerateMaster, `{"k":1}`, 0, "https://hook.example/x", 1, "", "", "", time.Time{}, 0, "")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	claimed, ok, err := svc.ClaimTask(context.Background(), "w1", []domain.Command{domain.CmdGenerateMaster}, 30, 0, "")
	if err != nil || !ok {
		t.Fatalf("ClaimTask: ok=%v err=%v", ok, err)
	}
	if claimed.ID != created.ID {
		t.Fatalf("claimed wrong task: %s != %s", claimed.ID, created.ID)
	}
	returned, err := svc.NackTask(context.Background(), claimed.ID, "w1", "", coretask.Nack{Reason: "fatal"})
	if err != nil {
		t.Fatalf("NackTask: %v", err)
	}
	if !returned.DeadLettered {
		t.Fatalf("expected the task dead-lettered with maxAttempts=1")
	}
	got := cb.snapshot()
	if len(got) != 1 {
		t.Fatalf("expected 1 callback call, got %d", len(got))
	}
	if got[0].rec.Status != domain.StatusFailed {
		t.Errorf("status: want FAILED, got %s", got[0].rec.Status)
	}
	if got[0].rec.Error != "fatal" {
		t.Errorf("error: want fatal, got %q", got[0].rec.Error)
	}
	if got[0].task.ID != created.ID {
		t.Errorf("task.ID mismatch: want %s, got %s", created.ID, got[0].task.ID)
	}
}

func TestNackNonTerminalDoesNotFireCallback(t *testing.T) {
	stores := openPebbleStores(t)
	taskRepo := stores.tasks
	mockSubRepo := &mockSubscriptionRepo{}
	notifier := NewNotifierService(mockSubRepo, nil, "test-secret", 5, nil, ratelimit.Bucket{}, nil)
	cb := &captureCallback{}
	// maxAttempts=5; first Nack should retry, not DLQ.
	svc := NewSchedulerService(taskRepo, notifier, cb, time.UTC, time.Now, 60, 50, 5, "exp_full_jitter", 5, 900)

	created, _ := svc.CreateTask(context.Background(), domain.CmdGenerateMaster, `{"k":1}`, 0, "https://hook.example/y", 5, "", "", "", time.Time{}, 0, "")
	_, _, _ = svc.ClaimTask(context.Background(), "w1", []domain.Command{domain.CmdGenerateMaster}, 30, 0, "")
	returned, _ := svc.NackTask(context.Background(), created.ID, "w1", "", coretask.Nack{DelaySeconds: 1, Reason: "retry-me"})
	if returned.DeadLettered {
		t.Fatalf("expected the task requeued on its first Nack with maxAttempts=5")
	}
	if got := cb.snapshot(); len(got) != 0 {
		t.Fatalf("expected 0 callback calls on retry, got %d", len(got))
	}
}
