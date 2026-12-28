package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// --- mock services ---

type mockSchedulerService struct {
	createFunc func(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
	claimFunc  func(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error)
	// claimManyFunc, when set, replaces a claim of several tasks. Otherwise it is one
	// claimFunc for each of them.
	claimManyFunc func(workerID string, commands []domain.Command, leaseSeconds, waitSeconds, max int, tenantID string) ([]*domain.Task, error)
	listFunc      func(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error)
	// DLQ administration (ADR 0009).
	getTaskFunc     func(ctx context.Context, id string) (*domain.Task, error)
	requeueTaskFunc func(ctx context.Context, taskID string) (*domain.Task, error)
	requeueDLQFunc  func(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error)
	deleteTaskFunc  func(ctx context.Context, taskID string) error
	// Tenant-scoped administration (ADR 0018).
	adminQueuesFunc func(ctx context.Context, tenantID string) (map[string]any, error)
	allQueuesFunc   func(ctx context.Context) (map[string]any, error)
	cleanupFunc     func(ctx context.Context, tenantID string, limit int, before time.Time) (int, error)
	leaseFunc       func(op, taskID, workerID, tenantID string) error
	// returned is the outcome of nack, defer and abandon (ADR 0016); nacked
	// and deferred are what the last nack and the last defer asked for.
	returned coretask.Returned
	nacked   coretask.Nack
	deferred struct {
		delaySeconds int
		reason       string
	}
	// released holds the claims given back because nobody received them.
	released []*domain.Task
	// Cancellation (ADR 0019): cancelRequested is what a heartbeat and a
	// progress report answer.
	cancelFunc      func(ctx context.Context, cancel coretask.Cancel) (*domain.Task, error)
	cancelRequested bool
}

// extendedLease is the end of every lease that a fake scheduler extends.
const extendedLease = "2026-12-25T10:05:01Z"

func (m *mockSchedulerService) ReleaseClaims(_ context.Context, claimed []*domain.Task) {
	m.released = append(m.released, claimed...)
}

func (m *mockSchedulerService) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error) {
	if m.createFunc != nil {
		return m.createFunc(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, runAt, delaySeconds, tenantID)
	}
	return &domain.Task{ID: "task-1", Command: cmd, Status: domain.StatusPending}, nil
}

func (m *mockSchedulerService) CreateTasks(creates []coretask.Create) []coretask.Created {
	out := make([]coretask.Created, len(creates))
	for i, c := range creates {
		out[i].Task, out[i].Err = m.CreateTask(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.DelaySeconds, c.TenantID)
	}
	return out
}

func (m *mockSchedulerService) ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error) {
	if m.claimFunc != nil {
		return m.claimFunc(ctx, workerID, commands, leaseSeconds, waitSeconds, tenantID)
	}
	return &domain.Task{ID: "task-1", Status: domain.StatusInProgress}, true, nil
}

// The HTTP handlers do not call the two waiting claims of the worker stream.
func (m *mockSchedulerService) AwaitTask(_, _ context.Context, _ string, _ []domain.Command, _ int, _ string) (*domain.Task, error) {
	return nil, errors.New("not used over HTTP")
}

func (m *mockSchedulerService) AwaitManyTasks(_, _ context.Context, _ string, _ []domain.Command, _, _ int, _ string) ([]*domain.Task, error) {
	return nil, errors.New("not used over HTTP")
}

func (m *mockSchedulerService) ClaimManyTasks(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds, waitSeconds, max int, tenantID string) ([]*domain.Task, error) {
	if m.claimManyFunc != nil {
		return m.claimManyFunc(workerID, commands, leaseSeconds, waitSeconds, max, tenantID)
	}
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

func (m *mockSchedulerService) Heartbeat(_ context.Context, taskID, workerID, tenantID string, _ int) (coretask.Extended, error) {
	return coretask.Extended{LeaseUntil: extendedLease, CancelRequested: m.cancelRequested}, m.leaseCall("heartbeat", taskID, workerID, tenantID)
}

func (m *mockSchedulerService) ReportProgress(_ context.Context, taskID, workerID, tenantID string, _ json.RawMessage) (bool, error) {
	return m.cancelRequested, m.leaseCall("progress", taskID, workerID, tenantID)
}

func (m *mockSchedulerService) CancellationAvailable() error { return nil }

func (m *mockSchedulerService) TaskToCancel(ctx context.Context, id string) (*domain.Task, error) {
	return m.GetTask(ctx, id)
}

func (m *mockSchedulerService) CancelTask(ctx context.Context, cancel coretask.Cancel) (*domain.Task, error) {
	if m.cancelFunc != nil {
		return m.cancelFunc(ctx, cancel)
	}
	return nil, domain.ErrTaskNotFound
}

func (m *mockSchedulerService) Abandon(_ context.Context, taskID, workerID, tenantID string) (coretask.Returned, error) {
	return m.returned, m.leaseCall("abandon", taskID, workerID, tenantID)
}

func (m *mockSchedulerService) NackTask(_ context.Context, taskID, workerID, tenantID string, nack coretask.Nack) (coretask.Returned, error) {
	m.nacked = nack
	return m.returned, m.leaseCall("nack", taskID, workerID, tenantID)
}

func (m *mockSchedulerService) DeferTask(_ context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (coretask.Returned, error) {
	m.deferred.delaySeconds, m.deferred.reason = delaySeconds, reason
	return m.returned, m.leaseCall("defer", taskID, workerID, tenantID)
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

func (m *mockSchedulerService) AdminQueuesAllTenants(ctx context.Context) (map[string]any, error) {
	if m.allQueuesFunc != nil {
		return m.allQueuesFunc(ctx)
	}
	return nil, nil
}

func (m *mockSchedulerService) QueueStats(context.Context, domain.Command, string) (*domain.QueueStats, error) {
	return nil, nil
}

func (m *mockSchedulerService) ListQueues(context.Context, domain.QueueQuery) (*domain.QueuePage, error) {
	return &domain.QueuePage{Queues: []domain.QueueStats{}}, nil
}

func (m *mockSchedulerService) ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error) {
	if m.listFunc != nil {
		return m.listFunc(ctx, cmd, tenantID, state, metadata, limit, cursor)
	}
	return &domain.TaskPage{Tasks: []*domain.Task{}}, nil
}

func (m *mockSchedulerService) RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error) {
	if m.requeueTaskFunc != nil {
		return m.requeueTaskFunc(ctx, taskID)
	}
	return nil, domain.ErrTaskNotFound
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
	return domain.ErrTaskNotFound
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
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Err: err}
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
	ctrl := NewBatchCreateTaskController(svc, testLimits)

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
	const taken = "TAKEN"
	svc := &mockSchedulerService{
		createFunc: func(_ context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, _ string, _ string, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
			if cmd == taken {
				return nil, domain.ErrTaskIDConflict
			}
			return &domain.Task{ID: "task-" + string(cmd), Status: domain.StatusPending}, nil
		},
	}
	ctrl := NewBatchCreateTaskController(svc, testLimits)

	body := jsonBody(t, map[string]any{
		"tasks": []map[string]any{
			{"command": "CMD1", "payload": "p1"},
			{"command": "", "payload": "p2"},
			{"command": taken, "payload": "p3"},
			{"command": "CMD4", "payload": "p4"},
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
	// One item the handler refuses, one the scheduler refuses, and the two
	// others are created.
	want := []*domain.Error{nil, domain.ErrInvalidCommand, domain.ErrTaskIDConflict, nil}
	if len(resp.Results) != len(want) {
		t.Fatalf("expected %d results, got %d", len(want), len(resp.Results))
	}
	for i, got := range resp.Results {
		if want[i] == nil {
			if got.Task == nil || got.Error != "" {
				t.Errorf("result %d should succeed: %+v", i, got)
			}
			continue
		}
		if got.Error != want[i].Code || got.Message != want[i].Message || got.Task != nil {
			t.Errorf("result %d: %+v; want the code and the message of %v", i, got, want[i])
		}
	}
}

// batchRecorder is a scheduler that remembers the batches it gets.
type batchRecorder struct{ batches [][]coretask.Create }

func (r *batchRecorder) CreateTasks(creates []coretask.Create) []coretask.Created {
	r.batches = append(r.batches, creates)
	out := make([]coretask.Created, len(creates))
	for i, c := range creates {
		if c.Command == "TAKEN" {
			out[i].Err = domain.ErrTaskIDConflict
			continue
		}
		out[i].Task = &domain.Task{ID: "made of " + c.Payload, Command: c.Command}
	}
	return out
}

// The scheduler gets the valid items of a request in one call and in their order,
// because it writes with one commit what comes in one call. Each outcome goes back to
// its own item.
func TestBatchCreateTask_GoesToTheSchedulerAtOnce(t *testing.T) {
	svc := &batchRecorder{}
	ctx, rec := newTestContext(t, jsonBody(t, map[string]any{"tasks": []map[string]any{
		{"command": "CMD", "payload": 1, "delaySeconds": -1},
		{"command": "CMD", "payload": 2},
		{"command": "TAKEN", "payload": 3},
		{"command": "not a command", "payload": 4},
		{"command": "CMD", "payload": 5},
	}}))
	NewBatchCreateTaskController(svc, testLimits).Handle(ctx)

	if len(svc.batches) != 1 {
		t.Fatalf("the scheduler got %d batches, want one", len(svc.batches))
	}
	payloads := make([]string, len(svc.batches[0]))
	for i, c := range svc.batches[0] {
		payloads[i] = c.Payload
	}
	if want := []string{"2", "3", "5"}; !slices.Equal(payloads, want) {
		t.Errorf("the scheduler got the items %q, want %q", payloads, want)
	}
	var resp struct {
		Results []batchCreateResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body.String(), err)
	}
	got := make([]string, len(resp.Results))
	for i, result := range resp.Results {
		if got[i] = result.Error; result.Task != nil {
			got[i] += result.Task.ID
		}
	}
	want := []string{errInvalidDelay.Code, "made of 2", domain.ErrTaskIDConflict.Code, domain.ErrInvalidCommand.Code, "made of 5"}
	if !slices.Equal(got, want) {
		t.Errorf("the items got %q, want %q", got, want)
	}
}

func TestBatchCreateTask_ExceedsMax(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchCreateTaskController(svc, testLimits)

	tasks := make([]map[string]any, 101)
	for i := range tasks {
		tasks[i] = map[string]any{"command": "CMD", "payload": "p"}
	}
	body := jsonBody(t, map[string]any{"tasks": tasks})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	expectError(t, "101 tasks", rec, domain.AsError(testLimits.CreateBatch(101)))
}

func TestBatchCreateTask_EmptyBody(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchCreateTaskController(svc, testLimits)

	body := jsonBody(t, map[string]any{})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	expectCode(t, "empty body", rec, domain.ErrInvalidRequest)
}

func TestBatchCreateTask_InvalidRunAt(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchCreateTaskController(svc, testLimits)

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
	if got := resp.Results[0]; got.Error != errInvalidRunAt.Code || got.Message != errInvalidRunAt.Message {
		t.Errorf("result %+v; want %v", got, errInvalidRunAt)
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
	ctrl := NewBatchClaimTaskController(svc, testLimits)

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
	ctrl := NewBatchClaimTaskController(svc, testLimits)

	body := jsonBody(t, map[string]any{"count": 3})
	ctx, _ := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	// gin's c.Status() sets the writer status without flushing to the recorder
	if ctx.Writer.Status() != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", ctx.Writer.Status())
	}
}

// The whole batch is one claim: with a claim for each task, each would wait for a sync
// of its own.
func TestBatchClaimTask_ClaimsOnce(t *testing.T) {
	var asked []string
	svc := &mockSchedulerService{
		claimManyFunc: func(workerID string, commands []domain.Command, leaseSeconds, waitSeconds, max int, _ string) ([]*domain.Task, error) {
			asked = append(asked, fmt.Sprintf("%s takes %d of %v for %ds, waits %ds", workerID, max, commands, leaseSeconds, waitSeconds))
			return []*domain.Task{{ID: "task-1"}, {ID: "task-2"}}, nil
		},
	}
	ctx, rec := newTestContext(t, jsonBody(t, map[string]any{"count": 5, "leaseSeconds": 90, "waitSeconds": 20}))
	setWorkerClaims(ctx, "worker-1", []string{"GENERATE_MASTER"})
	NewBatchClaimTaskController(svc, testLimits).Handle(ctx)

	if want := []string{"worker-1 takes 5 of [GENERATE_MASTER] for 90s, waits 20s"}; !slices.Equal(asked, want) {
		t.Errorf("claims: %q, want %q", asked, want)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "task-1") || !strings.Contains(rec.Body.String(), "task-2") {
		t.Errorf("answered %d %s, want both tasks", rec.Code, rec.Body.String())
	}
}

func TestBatchClaimTask_ExceedsMax(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchClaimTaskController(svc, testLimits)

	body := jsonBody(t, map[string]any{"count": 11})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	expectError(t, "count 11", rec, domain.AsError(testLimits.ClaimBatch(11)))
}

func TestBatchClaimTask_MissingClaims(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchClaimTaskController(svc, testLimits)

	body := jsonBody(t, map[string]any{"count": 1})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	expectError(t, "no claims", rec, domain.ErrUnauthorized)
}

func TestBatchClaimTask_ForbiddenCommand(t *testing.T) {
	svc := &mockSchedulerService{}
	ctrl := NewBatchClaimTaskController(svc, testLimits)

	body := jsonBody(t, map[string]any{
		"commands": []string{"NOT_ALLOWED"},
		"count":    1,
	})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"GENERATE_MASTER"})
	ctrl.Handle(ctx)

	expectError(t, "command outside the grant", rec, domain.ErrEventTypeNotAllowed)
}

func TestBatchClaimTask_ErrorReported(t *testing.T) {
	svc := &mockSchedulerService{
		claimFunc: func(_ context.Context, _ string, _ []domain.Command, _ int, _ int, _ string) (*domain.Task, bool, error) {
			return nil, false, errors.New("redis connection failed")
		},
	}
	ctrl := NewBatchClaimTaskController(svc, testLimits)

	body := jsonBody(t, map[string]any{"count": 3})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	expectError(t, "storage failure", rec, domain.ErrInternal)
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
	ctrl := NewBatchClaimTaskController(svc, testLimits)

	body := jsonBody(t, map[string]any{"count": 5})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Tasks   []*domain.Task `json:"tasks"`
		Error   string         `json:"error"`
		Message string         `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(resp.Tasks))
	}
	if resp.Error != domain.ErrInternal.Code || resp.Message != domain.ErrInternal.Message {
		t.Errorf("error %q %q; want the code and the message of an internal error", resp.Error, resp.Message)
	}
}

// --- Batch Submit Result Tests ---

func TestBatchSubmitResult_Success(t *testing.T) {
	svc := &mockResultsService{
		submitFunc: func(_ context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
			return &domain.ResultRecord{TaskID: taskID, Status: req.Status}, nil
		},
	}
	ctrl := NewBatchSubmitResultController(svc, testLimits)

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
				return nil, domain.ErrTaskNotFound
			}
			return &domain.ResultRecord{TaskID: taskID, Status: req.Status}, nil
		},
	}
	ctrl := NewBatchSubmitResultController(svc, testLimits)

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
	if got := resp.Results[1]; got.TaskID != "t2" || got.Error != domain.ErrTaskNotFound.Code || got.Message != domain.ErrTaskNotFound.Message || got.Result != nil {
		t.Errorf("second %+v; want the code and the message of its error", got)
	}
}

func TestBatchSubmitResult_MissingClaims(t *testing.T) {
	svc := &mockResultsService{}
	ctrl := NewBatchSubmitResultController(svc, testLimits)

	body := jsonBody(t, map[string]any{
		"results": []map[string]any{
			{"taskId": "t1", "status": "COMPLETED", "result": map[string]string{"out": "ok"}},
		},
	})
	ctx, rec := newTestContext(t, body)
	ctrl.Handle(ctx)

	expectError(t, "no claims", rec, domain.ErrUnauthorized)
}

func TestBatchSubmitResult_ExceedsMax(t *testing.T) {
	svc := &mockResultsService{}
	ctrl := NewBatchSubmitResultController(svc, testLimits)

	results := make([]map[string]any, 101)
	for i := range results {
		results[i] = map[string]any{"taskId": fmt.Sprintf("t%d", i), "status": "COMPLETED", "result": map[string]string{"k": "v"}}
	}
	body := jsonBody(t, map[string]any{"results": results})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	expectError(t, "101 results", rec, domain.AsError(testLimits.ResultBatch(101)))
}

func TestBatchSubmitResult_EmptyBody(t *testing.T) {
	svc := &mockResultsService{}
	ctrl := NewBatchSubmitResultController(svc, testLimits)

	body := jsonBody(t, map[string]any{})
	ctx, rec := newTestContext(t, body)
	setWorkerClaims(ctx, "worker-1", []string{"*"})
	ctrl.Handle(ctx)

	expectCode(t, "empty body", rec, domain.ErrInvalidRequest)
}

// A batch of results that stored nothing gets one answer: the client reads
// from the status whether to send it again, and nothing is said about a
// failure of the server.
func TestBatchSubmitResult_NothingStored(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want *domain.Error
	}{
		{fmt.Errorf("commit: %w", domain.ErrOutcomeUnknown), domain.ErrOutcomeUnknown},
		{errors.New("pebble: disk on fire"), domain.ErrInternal},
		{&fakeLeaderHint{url: "http://leader"}, domain.ErrLeaderUnavailable},
	} {
		svc := &mockResultsService{batchSubmitFunc: func(_ context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
			return []domain.BatchSubmitResponse{{TaskID: items[0].TaskID, Err: tc.err}}, tc.err
		}}
		ctx, rec := newTestContext(t, jsonBody(t, map[string]any{keyResults: []any{
			map[string]any{keyTaskID: "t1", keyStatus: "COMPLETED", keyResult: map[string]any{}},
		}}))
		setWorkerClaims(ctx, "worker-1", []string{"*"})
		NewBatchSubmitResultController(svc, testLimits).Handle(ctx)
		expectError(t, tc.err.Error(), rec, tc.want)
	}
}

// Verify that the mock satisfies the SchedulerService interface
var _ services.SchedulerService = (*mockSchedulerService)(nil)

// Verify that the mock satisfies the ResultsService interface
var _ services.ResultsService = (*mockResultsService)(nil)
