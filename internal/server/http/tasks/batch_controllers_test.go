package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// --- mock services ---

type mockSchedulerService struct {
	createFunc func(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
	claimFunc  func(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error)
	listFunc   func(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int, cursor string) (*domain.TaskPage, error)
	// DLQ administration (ADR 0009).
	getTaskFunc     func(ctx context.Context, id string) (*domain.Task, error)
	requeueTaskFunc func(ctx context.Context, taskID string) (*domain.Task, error)
	requeueDLQFunc  func(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error)
	deleteTaskFunc  func(ctx context.Context, taskID string) error
	// Tenant-scoped administration (ADR 0018).
	adminQueuesFunc func(ctx context.Context, tenantID string) (map[string]any, error)
	cleanupFunc     func(ctx context.Context, tenantID string, limit int, before time.Time) (int, error)
	leaseFunc       func(op, taskID, workerID, tenantID string) error
}

func (m *mockSchedulerService) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error) {
	if m.createFunc != nil {
		return m.createFunc(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, runAt, delaySeconds, tenantID)
	}
	return &domain.Task{ID: "task-1", Command: cmd, Status: domain.StatusPending}, nil
}

func (m *mockSchedulerService) ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error) {
	if m.claimFunc != nil {
		return m.claimFunc(ctx, workerID, commands, leaseSeconds, waitSeconds, tenantID)
	}
	return &domain.Task{ID: "task-1", Status: domain.StatusInProgress}, true, nil
}

func (m *mockSchedulerService) ClaimManyTasks(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, tenantID string) ([]*domain.Task, error) {
	out := make([]*domain.Task, 0, max)
	for range max {
		t, ok, err := m.ClaimTask(ctx, workerID, commands, leaseSeconds, 0, tenantID)
		if err != nil {
			return out, err
		}
		if !ok {
			break
		}
		out = append(out, t)
	}
	return out, nil
}

func (m *mockSchedulerService) Heartbeat(_ context.Context, taskID, workerID, tenantID string, _ int) error {
	return m.leaseCall("heartbeat", taskID, workerID, tenantID)
}

func (m *mockSchedulerService) ReportProgress(_ context.Context, taskID, workerID, tenantID string, _ json.RawMessage) error {
	return m.leaseCall("progress", taskID, workerID, tenantID)
}

func (m *mockSchedulerService) Abandon(_ context.Context, taskID, workerID, tenantID string) error {
	return m.leaseCall("abandon", taskID, workerID, tenantID)
}

func (m *mockSchedulerService) NackTask(_ context.Context, taskID, workerID, tenantID string, _ int, _ string) (int, bool, error) {
	return 0, false, m.leaseCall("nack", taskID, workerID, tenantID)
}

// leaseCall reports one lease-holder operation to leaseFunc, when set.
func (m *mockSchedulerService) leaseCall(op, taskID, workerID, tenantID string) error {
	if m.leaseFunc != nil {
		return m.leaseFunc(op, taskID, workerID, tenantID)
	}
	return nil
}

func (m *mockSchedulerService) GetTask(ctx context.Context, id string) (*domain.Task, error) {
	if m.getTaskFunc != nil {
		return m.getTaskFunc(ctx, id)
	}
	return nil, nil
}

func (m *mockSchedulerService) AdminQueues(ctx context.Context, tenantID string) (map[string]any, error) {
	if m.adminQueuesFunc != nil {
		return m.adminQueuesFunc(ctx, tenantID)
	}
	return nil, nil
}

func (m *mockSchedulerService) QueueStats(context.Context, domain.Command, string) (*domain.QueueStats, error) {
	return nil, nil
}

func (m *mockSchedulerService) ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int, cursor string) (*domain.TaskPage, error) {
	if m.listFunc != nil {
		return m.listFunc(ctx, cmd, tenantID, state, limit, cursor)
	}
	return &domain.TaskPage{Tasks: []*domain.Task{}}, nil
}

func (m *mockSchedulerService) RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error) {
	if m.requeueTaskFunc != nil {
		return m.requeueTaskFunc(ctx, taskID)
	}
	return nil, errors.New("not-found")
}

func (m *mockSchedulerService) RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error) {
	if m.requeueDLQFunc != nil {
		return m.requeueDLQFunc(ctx, cmd, tenantID, limit)
	}
	return &domain.DLQRequeue{}, nil
}

func (m *mockSchedulerService) DeleteTask(ctx context.Context, taskID string) error {
	if m.deleteTaskFunc != nil {
		return m.deleteTaskFunc(ctx, taskID)
	}
	return errors.New("not-found")
}

func (m *mockSchedulerService) CleanupExpired(ctx context.Context, tenantID string, limit int, before time.Time) (int, error) {
	if m.cleanupFunc != nil {
		return m.cleanupFunc(ctx, tenantID, limit, before)
	}
	return 0, nil
}

type mockResultsService struct {
	submitFunc      func(ctx context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error)
	batchSubmitFunc func(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error)
}

func (m *mockResultsService) Submit(ctx context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	if m.submitFunc != nil {
		return m.submitFunc(ctx, taskID, req)
	}
	return &domain.ResultRecord{TaskID: taskID, Status: req.Status}, nil
}

func (m *mockResultsService) BatchSubmit(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	if m.batchSubmitFunc != nil {
		return m.batchSubmitFunc(ctx, items)
	}
	// Default: delegate to Submit per item, mirroring the real service's per-item semantics.
	responses := make([]domain.BatchSubmitResponse, len(items))
	for i, item := range items {
		rec, err := m.Submit(ctx, item.TaskID, item.SubmitResultRequest)
		if err != nil {
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: err.Error()}
		} else {
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Result: rec}
		}
	}
	return responses, nil
}

func (m *mockResultsService) Get(context.Context, string) (*domain.ResultRecord, *domain.Task, error) {
	return nil, nil, nil
}

// --- helpers ---

func jsonBody(t *testing.T, v any) *bytes.Buffer {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return bytes.NewBuffer(b)
}

func newTestContext(t *testing.T, body *bytes.Buffer) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", body)
	ctx.Request.Header.Set("Content-Type", "application/json")
	return ctx, rec
}

func setWorkerClaims(c *gin.Context, subject string, eventTypes []string) {
	c.Set("workerClaims", &auth.Claims{
		Subject:    subject,
		EventTypes: eventTypes,
	})
}

// --- Batch Create Tests ---

func TestBatchCreateTask_Success(t *testing.T) {
	callCount := 0
	svc := &mockSchedulerService{
		createFunc: func(_ context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, _ string, _ string, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
			callCount++
			return &domain.Task{ID: fmt.Sprintf("task-%d", callCount), Command: cmd, Status: domain.StatusPending}, nil
		},
	}
	ctrl := NewBatchCreateTaskController(svc)

	body := jsonBody(t, map[string]any{
		"tasks": []map[string]any{
			{"command": "GENERATE_MASTER", "payload": map[string]string{"k": "v1"}},
			{"command": "GENERATE_CREATIVE", "payload": map[string]string{"k": "v2"}},
		},
	})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Results []batchCreateResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(resp.Results))
	}
	if resp.Results[0].Task == nil || resp.Results[0].Error != "" {
		t.Errorf("first result should succeed: %+v", resp.Results[0])
	}
	if resp.Results[1].Task == nil || resp.Results[1].Error != "" {
		t.Errorf("second result should succeed: %+v", resp.Results[1])
	}
	if callCount != 2 {
		t.Errorf("expected 2 service calls, got %d", callCount)
	}
}

func TestBatchCreateTask_PartialFailure(t *testing.T) {
	callCount := 0
	svc := &mockSchedulerService{
		createFunc: func(_ context.Context, _ domain.Command, _ string, _ int, _ string, _ int, _ string, _ string, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
			callCount++
			if callCount == 2 {
				return nil, errors.New("invalid command")
			}
			return &domain.Task{ID: fmt.Sprintf("task-%d", callCount), Status: domain.StatusPending}, nil
		},
	}
	ctrl := NewBatchCreateTaskController(svc)

	body := jsonBody(t, map[string]any{
		"tasks": []map[string]any{
			{"command": "CMD1", "payload": "p1"},
			{"command": "", "payload": "p2"},
			{"command": "CMD3", "payload": "p3"},
		},
	})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Results []batchCreateResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(resp.Results))
	}
	if resp.Results[0].Task == nil {
		t.Error("first result should succeed")
	}
	if resp.Results[1].Error == "" {
		t.Error("second result should have error")
	}
	if resp.Results[2].Task == nil {
		t.Error("third result should succeed")
	}
}

func TestBatchCreateTask_ExceedsMax(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchCreateTaskController(svc)

	tasks := make([]map[string]any, 101)
	for i := range tasks {
		tasks[i] = map[string]any{"command": "CMD", "payload": "p"}
	}
	body := jsonBody(t, map[string]any{"tasks": tasks})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestBatchCreateTask_EmptyBody(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchCreateTaskController(svc)

	body := jsonBody(t, map[string]any{})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestBatchCreateTask_InvalidRunAt(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchCreateTaskController(svc)

	body := jsonBody(t, map[string]any{
		"tasks": []map[string]any{
			{"command": "CMD1", "payload": "p1", "runAt": "not-a-date"},
		},
	})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var resp struct {
		Results []batchCreateResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Results[0].Error == "" {
		t.Error("expected error for invalid runAt")
	}
}

// --- Batch Claim Tests ---

func TestBatchClaimTask_Success(t *testing.T) {
	callCount := 0
	svc := &mockSchedulerService{
		claimFunc: func(_ context.Context, _ string, _ []domain.Command, _ int, _ int, _ string) (*domain.Task, bool, error) {
			callCount++
			if callCount > 3 {
				return nil, false, nil
			}
			return &domain.Task{ID: fmt.Sprintf("task-%d", callCount), Status: domain.StatusInProgress}, true, nil
		},
	}
	ctrl := NewBatchClaimTaskController(svc)

	body := jsonBody(t, map[string]any{
		"commands": []string{"GENERATE_MASTER"},
		"count":    5,
	})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Tasks []*domain.Task `json:"tasks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Tasks) != 3 {
		t.Fatalf("expected 3 tasks (available), got %d", len(resp.Tasks))
	}
}

func TestBatchClaimTask_NoTasks(t *testing.T) {
	svc := &mockSchedulerService{
		claimFunc: func(_ context.Context, _ string, _ []domain.Command, _ int, _ int, _ string) (*domain.Task, bool, error) {
			return nil, false, nil
		},
	}
	ctrl := NewBatchClaimTaskController(svc)

	body := jsonBody(t, map[string]any{"count": 3})
	ctx, _ := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	// gin's c.Status() sets the writer status without flushing to the recorder
	if ctx.Writer.Status() != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", ctx.Writer.Status())
	}
}

func TestBatchClaimTask_ExceedsMax(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchClaimTaskController(svc)

	body := jsonBody(t, map[string]any{"count": 11})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestBatchClaimTask_MissingClaims(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchClaimTaskController(svc)

	body := jsonBody(t, map[string]any{"count": 1})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestBatchClaimTask_ForbiddenCommand(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchClaimTaskController(svc)

	body := jsonBody(t, map[string]any{
		"commands": []string{"NOT_ALLOWED"},
		"count":    1,
	})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"GENERATE_MASTER"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
}

func TestBatchClaimTask_ErrorReported(t *testing.T) {
	svc := &mockSchedulerService{
		claimFunc: func(_ context.Context, _ string, _ []domain.Command, _ int, _ int, _ string) (*domain.Task, bool, error) {
			return nil, false, errors.New("redis connection failed")
		},
	}
	ctrl := NewBatchClaimTaskController(svc)

	body := jsonBody(t, map[string]any{"count": 3})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBatchClaimTask_PartialErrorReported(t *testing.T) {
	callCount := 0
	svc := &mockSchedulerService{
		claimFunc: func(_ context.Context, _ string, _ []domain.Command, _ int, _ int, _ string) (*domain.Task, bool, error) {
			callCount++
			if callCount > 2 {
				return nil, false, errors.New("connection lost")
			}
			return &domain.Task{ID: fmt.Sprintf("task-%d", callCount), Status: domain.StatusInProgress}, true, nil
		},
	}
	ctrl := NewBatchClaimTaskController(svc)

	body := jsonBody(t, map[string]any{"count": 5})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Tasks []*domain.Task `json:"tasks"`
		Error string         `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(resp.Tasks))
	}
	if resp.Error == "" {
		t.Error("expected error field in response")
	}
}

// --- Batch Submit Result Tests ---

func TestBatchSubmitResult_Success(t *testing.T) {
	svc := &mockResultsService{
		submitFunc: func(_ context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
			return &domain.ResultRecord{TaskID: taskID, Status: req.Status}, nil
		},
	}
	ctrl := NewBatchSubmitResultController(svc)

	body := jsonBody(t, map[string]any{
		"results": []map[string]any{
			{"taskId": "t1", "status": "COMPLETED", "result": map[string]string{"out": "ok"}},
			{"taskId": "t2", "status": "FAILED", "error": "something went wrong"},
		},
	})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Results []batchSubmitResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(resp.Results))
	}
	if resp.Results[0].Error != "" || resp.Results[0].Result == nil {
		t.Errorf("first should succeed: %+v", resp.Results[0])
	}
	if resp.Results[1].Error != "" || resp.Results[1].Result == nil {
		t.Errorf("second should succeed: %+v", resp.Results[1])
	}
}

func TestBatchSubmitResult_PartialFailure(t *testing.T) {
	svc := &mockResultsService{
		submitFunc: func(_ context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
			if taskID == "t2" {
				return nil, errors.New("task not found")
			}
			return &domain.ResultRecord{TaskID: taskID, Status: req.Status}, nil
		},
	}
	ctrl := NewBatchSubmitResultController(svc)

	body := jsonBody(t, map[string]any{
		"results": []map[string]any{
			{"taskId": "t1", "status": "COMPLETED", "result": map[string]string{"out": "ok"}},
			{"taskId": "t2", "status": "COMPLETED", "result": map[string]string{"out": "ok"}},
		},
	})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var resp struct {
		Results []batchSubmitResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Results[0].Error != "" || resp.Results[0].Result == nil {
		t.Error("first should succeed")
	}
	if resp.Results[1].Error == "" {
		t.Error("second should have error")
	}
}

func TestBatchSubmitResult_MissingClaims(t *testing.T) {
	svc := &mockResultsService{}
	ctrl := NewBatchSubmitResultController(svc)

	body := jsonBody(t, map[string]any{
		"results": []map[string]any{
			{"taskId": "t1", "status": "COMPLETED", "result": map[string]string{"out": "ok"}},
		},
	})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestBatchSubmitResult_ExceedsMax(t *testing.T) {
	svc := &mockResultsService{}
	ctrl := NewBatchSubmitResultController(svc)

	results := make([]map[string]any, 101)
	for i := range results {
		results[i] = map[string]any{"taskId": fmt.Sprintf("t%d", i), "status": "COMPLETED", "result": map[string]string{"k": "v"}}
	}
	body := jsonBody(t, map[string]any{"results": results})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestBatchSubmitResult_EmptyBody(t *testing.T) {
	svc := &mockResultsService{}
	ctrl := NewBatchSubmitResultController(svc)

	body := jsonBody(t, map[string]any{})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

// Verify that the mock satisfies the SchedulerService interface
var _ services.SchedulerService = (*mockSchedulerService)(nil)

// Verify that the mock satisfies the ResultsService interface
var _ services.ResultsService = (*mockResultsService)(nil)
