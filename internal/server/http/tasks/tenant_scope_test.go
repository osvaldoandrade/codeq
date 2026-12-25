package tasks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the handlers to ADR 0018 rule 1: the tenant of
// the token is part of every call a handler makes on behalf of the caller.

const scopeTenant = "tenant-a"

func TestQueuesAdminControllerAsksForTheCallersTenant(t *testing.T) {
	var asked []string
	svc := &mockSchedulerService{adminQueuesFunc: func(_ context.Context, tenantID string) (map[string]any, error) {
		asked = append(asked, tenantID)
		return map[string]any{"codeq:q:render:" + tenantID + ":pending:0": int64(2)}, nil
	}}
	c, rec := newTestContext(t, jsonBody(t, map[string]any{}))
	c.Set("tenantID", scopeTenant)
	NewQueuesAdminController(svc).Handle(c)

	if rec.Code != http.StatusOK || len(asked) != 1 || asked[0] != scopeTenant {
		t.Fatalf("status %d, tenants asked %q; want 200 and only %q", rec.Code, asked, scopeTenant)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"codeq:q:render:tenant-a:pending:0":2}` {
		t.Fatalf("body %s", got)
	}
}

func TestQueuesAdminControllerReportsAStorageFailure(t *testing.T) {
	svc := &mockSchedulerService{adminQueuesFunc: func(context.Context, string) (map[string]any, error) {
		return nil, errors.New("storage unavailable")
	}}
	c, rec := newTestContext(t, jsonBody(t, map[string]any{}))
	c.Set("tenantID", scopeTenant)
	NewQueuesAdminController(svc).Handle(c)

	if rec.Code != http.StatusInternalServerError || !bodyHasError(t, rec, "storage unavailable") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

type cleanupCall struct {
	tenant string
	limit  int
	before time.Time
}

// serveCleanup posts body to the cleanup route as scopeTenant. The service
// answers deleted and err and records what it was asked.
func serveCleanup(t *testing.T, body map[string]any, deleted int, err error) (*httptest.ResponseRecorder, []cleanupCall) {
	t.Helper()
	var calls []cleanupCall
	svc := &mockSchedulerService{cleanupFunc: func(_ context.Context, tenantID string, limit int, before time.Time) (int, error) {
		calls = append(calls, cleanupCall{tenantID, limit, before})
		return deleted, err
	}}
	c, rec := newTestContext(t, jsonBody(t, body))
	c.Set("tenantID", scopeTenant)
	NewCleanupExpiredController(svc).Handle(c)
	return rec, calls
}

func TestCleanupControllerAsksForTheCallersTenant(t *testing.T) {
	cutoff := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	rec, calls := serveCleanup(t, map[string]any{"limit": 25, keyBefore: cutoff.Format(time.RFC3339)}, 7, nil)
	if rec.Code != http.StatusOK || len(calls) != 1 {
		t.Fatalf("status %d, %d calls; body %s", rec.Code, len(calls), rec.Body.String())
	}
	if got := calls[0]; got.tenant != scopeTenant || got.limit != 25 || !got.before.Equal(cutoff) {
		t.Fatalf("service asked %+v; want tenant %q, limit 25, cutoff %s", got, scopeTenant, cutoff)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"before":"2026-01-02T03:04:05Z","deleted":7,"limit":25}` {
		t.Fatalf("body %s", got)
	}
}

func TestCleanupControllerDefaultsTheCutoffToNow(t *testing.T) {
	start := time.Now()
	rec, calls := serveCleanup(t, map[string]any{}, 0, nil)
	if rec.Code != http.StatusOK || len(calls) != 1 {
		t.Fatalf("status %d, %d calls", rec.Code, len(calls))
	}
	if got := calls[0].before; got.Before(start.Add(-time.Second)) || got.After(time.Now()) {
		t.Fatalf("default cutoff %s is not now", got)
	}
}

func TestCleanupControllerRefusesAFutureOrMalformedCutoff(t *testing.T) {
	rec, calls := serveCleanup(t, map[string]any{keyBefore: "2999-01-01T00:00:00Z"}, 0, domain.ErrCleanupBeforeInFuture)
	if rec.Code != http.StatusBadRequest || !bodyHasError(t, rec, domain.ErrCleanupBeforeInFuture.Message) || len(calls) != 1 {
		t.Fatalf("future cutoff: status %d body %s", rec.Code, rec.Body.String())
	}
	rec, calls = serveCleanup(t, map[string]any{keyBefore: "tomorrow"}, 0, nil)
	if rec.Code != http.StatusBadRequest || len(calls) != 0 {
		t.Fatalf("malformed cutoff: status %d, %d calls, body %s", rec.Code, len(calls), rec.Body.String())
	}
}

func TestCleanupControllerReportsAStorageFailure(t *testing.T) {
	rec, _ := serveCleanup(t, map[string]any{}, 0, errors.New("storage unavailable"))
	if rec.Code != http.StatusInternalServerError || !bodyHasError(t, rec, "storage unavailable") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

// leaseRoute posts body to one lease-holder route as scopeWorkerID of
// scopeTenant for task scopeTaskID and returns what the scheduler was asked.
func leaseRoute(t *testing.T, handle func(leaseHolder) gin.HandlerFunc, body map[string]any, answer error) (*httptest.ResponseRecorder, []string) {
	t.Helper()
	var calls []string
	svc := &mockSchedulerService{leaseFunc: func(op, taskID, workerID, tenantID string) error {
		calls = append(calls, strings.Join([]string{op, taskID, workerID, tenantID}, "|"))
		return answer
	}}
	c, rec := newTestContext(t, jsonBody(t, body))
	c.Params = gin.Params{{Key: "id", Value: scopeTaskID}}
	c.Set("tenantID", scopeTenant)
	setWorkerClaims(c, scopeWorkerID, []string{"*"})
	handle(svc)(c)
	return rec, calls
}

const (
	scopeTaskID   = "task-1"
	scopeWorkerID = "worker-1"
)

// leaseRoutes are the four lease-holder routes the scheduler serves, with a
// body each accepts and the status each gives an unknown task today.
func leaseRoutes() map[string]struct {
	handle        func(leaseHolder) gin.HandlerFunc
	body          map[string]any
	unknownStatus int
} {
	return map[string]struct {
		handle        func(leaseHolder) gin.HandlerFunc
		body          map[string]any
		unknownStatus int
	}{
		"heartbeat": {func(s leaseHolder) gin.HandlerFunc { return NewHeartbeatController(s).Handle }, map[string]any{"extendSeconds": 30}, http.StatusInternalServerError},
		"progress":  {func(s leaseHolder) gin.HandlerFunc { return NewProgressController(s).Handle }, map[string]any{"progress": 1}, http.StatusNotFound},
		"abandon":   {func(s leaseHolder) gin.HandlerFunc { return NewAbandonController(s).Handle }, map[string]any{}, http.StatusInternalServerError},
		"nack":      {func(s leaseHolder) gin.HandlerFunc { return NewNackController(s).Handle }, map[string]any{"delaySeconds": 0}, http.StatusNotFound},
	}
}

func TestLeaseHolderRoutesPassTheTokensWorkerAndTenant(t *testing.T) {
	for op, route := range leaseRoutes() {
		rec, calls := leaseRoute(t, route.handle, route.body, nil)
		want := strings.Join([]string{op, scopeTaskID, scopeWorkerID, scopeTenant}, "|")
		if rec.Code != http.StatusOK || len(calls) != 1 || calls[0] != want {
			t.Fatalf("%s: status %d, scheduler asked %q; want %q", op, rec.Code, calls, want)
		}
	}
}

// TestLeaseHolderRoutesAnswerATaskOfAnotherTenantAsUnknown: the scheduler
// reports a task of another tenant with the sentinel of an unknown task, so
// the route gives both the same status and body.
func TestLeaseHolderRoutesAnswerATaskOfAnotherTenantAsUnknown(t *testing.T) {
	for op, route := range leaseRoutes() {
		rec, _ := leaseRoute(t, route.handle, route.body, errors.New(repoNotFound))
		if rec.Code != route.unknownStatus || strings.TrimSpace(rec.Body.String()) != `{"error":"not-found"}` {
			t.Fatalf("%s: status %d body %s; want %d not-found", op, rec.Code, rec.Body.String(), route.unknownStatus)
		}
	}
}

// TestResultRoutesSubmitAsTheTokensWorkerAndTenant: the worker and the tenant
// of a result come from the token. A body that names either is not believed.
func TestResultRoutesSubmitAsTheTokensWorkerAndTenant(t *testing.T) {
	var seen []domain.SubmitResultRequest
	svc := &mockResultsService{submitFunc: func(_ context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
		seen = append(seen, req)
		return &domain.ResultRecord{TaskID: taskID, Status: req.Status}, nil
	}}
	named := map[string]any{keyStatus: "COMPLETED", keyResult: map[string]any{"ok": true}, "workerId": "someone-else", "tenantId": "tenant-b", "TenantID": "tenant-b"}

	c, rec := newTestContext(t, jsonBody(t, named))
	c.Params = gin.Params{{Key: "id", Value: scopeTaskID}}
	c.Set("tenantID", scopeTenant)
	setWorkerClaims(c, scopeWorkerID, []string{"*"})
	NewSubmitResultController(svc).Handle(c)
	if rec.Code != http.StatusOK || len(seen) != 1 {
		t.Fatalf("single: status %d, %d submissions, body %s", rec.Code, len(seen), rec.Body.String())
	}

	batchItem := map[string]any{keyTaskID: scopeTaskID}
	for k, v := range named {
		batchItem[k] = v
	}
	c, rec = newTestContext(t, jsonBody(t, map[string]any{keyResults: []any{batchItem, batchItem}}))
	c.Set("tenantID", scopeTenant)
	setWorkerClaims(c, scopeWorkerID, []string{"*"})
	NewBatchSubmitResultController(svc).Handle(c)
	if rec.Code != http.StatusOK || len(seen) != 3 {
		t.Fatalf("batch: status %d, %d submissions, body %s", rec.Code, len(seen), rec.Body.String())
	}
	for i, req := range seen {
		if req.WorkerID != scopeWorkerID || req.TenantID != scopeTenant {
			t.Fatalf("submission %d ran as worker %q of tenant %q; want %q of %q", i, req.WorkerID, req.TenantID, scopeWorkerID, scopeTenant)
		}
	}
}
