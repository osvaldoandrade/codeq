package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// mockUploader for testing
type mockResultsUploader struct {
	shouldFail bool
}

func (m *mockResultsUploader) UploadBytes(ctx context.Context, objPath string, contentType string, data []byte) (string, error) {
	if m.shouldFail {
		return "", &mockResultsError{"upload failed"}
	}
	return "https://example.com/" + objPath, nil
}

type mockResultsError struct {
	msg string
}

func (e *mockResultsError) Error() string {
	return e.msg
}

func TestNewResultsService(t *testing.T) {
	repo := openPebbleStores(t).results
	uploader := &mockResultsUploader{}
	logger := slog.Default()
	now := time.Now

	svc := NewResultsService(repo, uploader, nil, logger, now, time.UTC)
	if svc == nil {
		t.Fatal("Expected service to be non-nil")
	}
}

func TestResultsServiceGetTaskNotFound(t *testing.T) {
	repo := openPebbleStores(t).results
	uploader := &mockResultsUploader{}
	logger := slog.Default()
	now := time.Now

	svc := NewResultsService(repo, uploader, nil, logger, now, time.UTC)

	_, _, err := svc.Get(context.Background(), "nonexistent-task")
	if !errors.Is(err, domain.ErrTaskNotFound) {
		t.Errorf("Expected ErrTaskNotFound, got %v", err)
	}
}

func TestResultsServiceGetResultNotFound(t *testing.T) {
	stores := openPebbleStores(t)
	taskRepo := stores.tasks
	task, _ := taskRepo.Enqueue(context.Background(), domain.CmdGenerateMaster, `{"test":"data"}`, 0, "", 5, "", "", "", time.Time{}, "")

	repo := stores.results
	uploader := &mockResultsUploader{}
	logger := slog.Default()
	now := time.Now

	svc := NewResultsService(repo, uploader, nil, logger, now, time.UTC)

	_, got, err := svc.Get(context.Background(), task.ID)
	if !errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrTaskNotFound) {
		t.Errorf("Expected ErrNotFound, got %v", err)
	}
	if got == nil || got.ID != task.ID {
		t.Errorf("the task without a result = %+v, want it returned with the error", got)
	}
}

// withoutResult is a store with one task, whose result it does not find.
type withoutResult struct {
	repository.ResultRepository
	task domain.Task
}

func (s withoutResult) GetTaskAndResult(context.Context, string) (*domain.Task, *domain.ResultRecord, error) {
	return &s.task, nil, domain.ErrNotFound
}

// TestATaskThatEndedWithoutAResultSaysHow: the task is all there is to say how it
// ended. One that had a result is just being removed.
func TestATaskThatEndedWithoutAResultSaysHow(t *testing.T) {
	ended := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		status    domain.TaskStatus
		resultKey string
		found     bool
	}{
		{domain.StatusPending, "", false},
		{domain.StatusInProgress, "", false},
		{domain.StatusFailed, "", true},
		{domain.StatusCancelled, "", true},
		{domain.StatusCompleted, "codeq:results", false},
	} {
		task := domain.Task{ID: "t", Status: tc.status, Error: "why", FinishedAt: &ended, ResultKey: tc.resultKey}
		svc := NewResultsService(withoutResult{task: task}, nil, nil, slog.Default(), time.Now, time.UTC)
		result, got, err := svc.Get(context.Background(), task.ID)
		if got == nil || got.ID != task.ID {
			t.Errorf("%s: the task is %v", tc.status, got)
		}
		if !tc.found {
			if result != nil || !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s: %v, %v; want %v", tc.status, result, err, domain.ErrNotFound)
			}
			continue
		}
		if want := (domain.ResultRecord{TaskID: task.ID, Status: tc.status, Error: "why", CompletedAt: ended}); err != nil || !reflect.DeepEqual(*result, want) {
			t.Errorf("%s: %+v, %v; want %+v", tc.status, result, err, want)
		}
	}
}

func TestResultsServiceBatchSubmit(t *testing.T) {
	stores := openPebbleStores(t)
	taskRepo := stores.tasks

	// Create 3 tasks
	task1, _ := taskRepo.Enqueue(context.Background(), domain.CmdGenerateMaster, `{"test":"data1"}`, 0, "", 5, "", "", "", time.Time{}, "")
	task2, _ := taskRepo.Enqueue(context.Background(), domain.CmdGenerateMaster, `{"test":"data2"}`, 0, "", 5, "", "", "", time.Time{}, "")
	task3, _ := taskRepo.Enqueue(context.Background(), domain.CmdGenerateMaster, `{"test":"data3"}`, 0, "", 5, "", "", "", time.Time{}, "")

	// Claim tasks to move them to in-progress
	cmds := []domain.Command{domain.CmdGenerateMaster}
	_, _, _ = taskRepo.Claim(context.Background(), "worker1", cmds, 30, 1, 5, "")
	_, _, _ = taskRepo.Claim(context.Background(), "worker1", cmds, 30, 1, 5, "")
	_, _, _ = taskRepo.Claim(context.Background(), "worker1", cmds, 30, 1, 5, "")

	resultRepo := stores.results
	uploader := &mockResultsUploader{}
	logger := slog.Default()
	now := time.Now

	svc := NewResultsService(resultRepo, uploader, nil, logger, now, time.UTC)

	// Prepare batch submit items
	items := []domain.BatchSubmitItem{
		{
			TaskID: task1.ID,
			SubmitResultRequest: domain.SubmitResultRequest{
				WorkerID: "worker1",
				Status:   domain.StatusCompleted,
				Result:   map[string]any{"output": "result1"},
			},
		},
		{
			TaskID: task2.ID,
			SubmitResultRequest: domain.SubmitResultRequest{
				WorkerID: "worker1",
				Status:   domain.StatusCompleted,
				Result:   map[string]any{"output": "result2"},
			},
		},
		{
			TaskID: task3.ID,
			SubmitResultRequest: domain.SubmitResultRequest{
				WorkerID: "worker1",
				Status:   domain.StatusFailed,
				Error:    "Task failed due to timeout",
			},
		},
	}

	// Execute batch submit
	responses, err := svc.BatchSubmit(context.Background(), items)
	if err != nil {
		t.Fatalf("BatchSubmit failed: %v", err)
	}

	// Validate responses
	if len(responses) != 3 {
		t.Errorf("Expected 3 responses, got %d", len(responses))
	}

	for i, resp := range responses {
		if resp.Err != nil {
			t.Errorf("Response %d has error: %v", i, resp.Err)
		}
		if resp.Result == nil && items[i].SubmitResultRequest.Status != domain.StatusFailed {
			t.Errorf("Response %d missing result", i)
		}
	}

	// Verify tasks were completed by checking they're no longer in-progress
	task, _ := taskRepo.Get(context.Background(), task1.ID)
	if task.Status != domain.StatusCompleted {
		t.Errorf("Expected task1 status to be COMPLETED, got %s", task.Status)
	}
}

func TestResultsServiceSubmit(t *testing.T) {
	const (
		workerID = "submit-worker"
		tenantID = "tenant-a"
	)
	stores := openPebbleStores(t)
	ctx := context.Background()
	_, err := stores.tasks.Enqueue(ctx, domain.CmdGenerateMaster, `{"k":"v"}`, 0, "https://example.com/hook", 5, "", "", "", time.Time{}, tenantID)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	claimed, ok, err := stores.tasks.Claim(ctx, workerID, []domain.Command{domain.CmdGenerateMaster}, 30, 1, 5, tenantID)
	if err != nil || !ok || claimed == nil {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}

	svc := NewResultsService(stores.results, &mockResultsUploader{}, nil, slog.Default(), time.Now, time.UTC)

	if _, err := svc.Submit(ctx, "missing", domain.SubmitResultRequest{Status: domain.StatusCompleted, Result: map[string]any{"ok": true}}); !errors.Is(err, domain.ErrTaskNotFound) {
		t.Fatalf("missing task: %v", err)
	}

	pending, err := stores.tasks.Enqueue(ctx, domain.CmdGenerateMaster, `{}`, 0, "", 5, "", "", "", time.Time{}, tenantID)
	if err != nil {
		t.Fatalf("enqueue pending: %v", err)
	}
	if _, err := svc.Submit(ctx, pending.ID, domain.SubmitResultRequest{WorkerID: workerID, TenantID: tenantID, Status: domain.StatusCompleted, Result: map[string]any{"ok": true}}); !errors.Is(err, domain.ErrTaskNotInProgress) {
		t.Fatalf("pending submit: %v", err)
	}
	if _, err := svc.Submit(ctx, claimed.ID, domain.SubmitResultRequest{WorkerID: "other", TenantID: tenantID, Status: domain.StatusCompleted, Result: map[string]any{"ok": true}}); !errors.Is(err, domain.ErrNotLeaseOwner) {
		t.Fatalf("wrong worker: %v", err)
	}
	if _, err := svc.Submit(ctx, claimed.ID, domain.SubmitResultRequest{WorkerID: workerID, TenantID: tenantID, Status: domain.StatusFailed}); !errors.Is(err, errErrorRequired) {
		t.Fatalf("missing error: %v", err)
	}
	if _, err := svc.Submit(ctx, claimed.ID, domain.SubmitResultRequest{WorkerID: workerID, TenantID: tenantID, Status: "NOPE"}); !errors.Is(err, errInvalidStatus) {
		t.Fatalf("invalid status: %v", err)
	}

	rec, err := svc.Submit(ctx, claimed.ID, domain.SubmitResultRequest{
		WorkerID: workerID,
		TenantID: tenantID,
		Status:   domain.StatusCompleted,
		Result:   map[string]any{"ok": true},
		Artifacts: []domain.ArtifactIn{
			{Name: "link", URL: "https://example.com/link"},
			{Name: "blob", ContentBase64: "aGVsbG8=", ContentType: "text/plain"},
			{Name: "skip"},
		},
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if rec.Status != domain.StatusCompleted || len(rec.Artifacts) != 2 {
		t.Fatalf("record status=%s artifacts=%d", rec.Status, len(rec.Artifacts))
	}
	got, taskAfter, err := svc.Get(ctx, claimed.ID)
	if err != nil || got == nil || taskAfter.Status != domain.StatusCompleted {
		t.Fatalf("get after submit: rec=%v task=%v err=%v", got, taskAfter, err)
	}
}

// TestEveryResultIsCounted: a worker stream sends its results in batches, and
// they count like the ones that come alone.
func TestEveryResultIsCounted(t *testing.T) {
	t.Parallel()
	const worker = "worker"
	ctx := context.Background()
	outcomes := []domain.SubmitResultRequest{
		{WorkerID: worker, Status: domain.StatusCompleted},
		{WorkerID: worker, Status: domain.StatusFailed, Error: "it broke"},
		// A batch submits this one alone, because its artifact has to be stored first.
		{WorkerID: worker, Status: domain.StatusFailed, Error: "see the log", Artifacts: []domain.ArtifactIn{inlineArtifact("log.txt")}},
	}
	for name, submit := range map[string]func(svc ResultsService, ids []string) error{
		"alone": func(svc ResultsService, ids []string) error {
			for i, id := range ids {
				if _, err := svc.Submit(ctx, id, outcomes[i]); err != nil {
					return err
				}
			}
			return nil
		},
		"batch": func(svc ResultsService, ids []string) error {
			var items []domain.BatchSubmitItem
			for i, id := range ids {
				items = append(items, domain.BatchSubmitItem{TaskID: id, SubmitResultRequest: outcomes[i]})
			}
			// The last one is refused and must not count.
			items = append(items, domain.BatchSubmitItem{TaskID: "unknown", SubmitResultRequest: outcomes[0]})
			responses, err := svc.BatchSubmit(ctx, items)
			for _, response := range responses[:len(ids)] {
				err = errors.Join(err, response.Err)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stores := openPebbleStores(t)
			// The counters are those of the process, and a second run of the test adds to them.
			command := domain.Command(fmt.Sprintf("COUNTED_RESULTS_%s_%d", name, time.Now().UnixNano()))
			var ids []string
			for range outcomes {
				if _, err := stores.tasks.Enqueue(ctx, command, `{}`, 0, "", 5, "", "", "", time.Time{}, ""); err != nil {
					t.Fatal(err)
				}
				task, _, err := stores.tasks.Claim(ctx, worker, []domain.Command{command}, 30, 1, 5, "")
				if err != nil || task == nil {
					t.Fatalf("claimed %v, %v", task, err)
				}
				ids = append(ids, task.ID)
			}
			svc := NewResultsService(stores.results, &mockResultsUploader{}, nil, slog.Default(), time.Now, time.UTC)
			if err := submit(svc, ids); err != nil {
				t.Fatal(err)
			}
			for status, want := range map[domain.TaskStatus]struct {
				reason  string
				results float64
			}{domain.StatusCompleted: {"", 1}, domain.StatusFailed: {coretask.ReasonFailedResult, 2}} {
				labels := map[string]string{"command": string(command), "status": string(status)}
				counted := metric.Process(t)
				if n := counted.Total("codeq_task_processing_latency_seconds_count", labels); n != want.results {
					t.Errorf("%v latencies of %s tasks, want %v", n, status, want.results)
				}
				labels["reason"] = want.reason
				if n := counted.Total("codeq_task_completed_total", labels); n != want.results {
					t.Errorf("%v %s tasks were counted for the reason %q, want %v", n, status, want.reason, want.results)
				}
			}
		})
	}
}
