package tasks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/auth"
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

	expectError(t, "storage failure", rec, domain.ErrInternal)
}

// TestQueuesAdminControllerLooksPastTheTenantOnlyWhenLetThrough: the handler
// goes by what the middleware decided, never by the parameter itself.
func TestQueuesAdminControllerLooksPastTheTenantOnlyWhenLetThrough(t *testing.T) {
	var asked []string
	svc := &mockSchedulerService{
		adminQueuesFunc: func(_ context.Context, tenantID string) (map[string]any, error) {
			asked = append(asked, tenantID)
			return map[string]any{}, nil
		},
		allQueuesFunc: func(context.Context) (map[string]any, error) {
			asked = append(asked, "every tenant")
			return map[string]any{"codeq:q:render:tenant-a:pending:0": int64(2), "codeq:q:render:tenant-b:dlq": int64(1)}, nil
		},
	}
	serve := func(guards ...gin.HandlerFunc) *httptest.ResponseRecorder {
		asked = nil
		c, rec := newTestContext(t, jsonBody(t, map[string]any{}))
		c.Request.URL.RawQuery = "allTenants=true"
		c.Set("tenantID", scopeTenant)
		c.Set("userClaims", &auth.Claims{Scopes: []string{auth.ScopeOperator}})
		for _, guard := range guards {
			guard(c)
		}
		NewQueuesAdminController(svc).Handle(c)
		return rec
	}
	if rec := serve(); rec.Code != http.StatusOK || !slices.Equal(asked, []string{scopeTenant}) {
		t.Fatalf("without the guard: status %d, asked for %q; want only the caller's tenant", rec.Code, asked)
	}
	rec := serve(middleware.OperatorForAllTenants(middleware.RequireScope()))
	if rec.Code != http.StatusOK || !slices.Equal(asked, []string{"every tenant"}) {
		t.Fatalf("an operator: status %d, asked for %q; want every tenant", rec.Code, asked)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"codeq:q:render:tenant-a:pending:0":2,"codeq:q:render:tenant-b:dlq":1}` {
		t.Fatalf("body %s", got)
	}

	svc.allQueuesFunc = func(context.Context) (map[string]any, error) { return nil, errors.New("storage unavailable") }
	expectError(t, "storage failure", serve(middleware.OperatorForAllTenants(middleware.RequireScope())), domain.ErrInternal)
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
	expectError(t, "future cutoff", rec, domain.ErrCleanupBeforeInFuture)
	if len(calls) != 1 {
		t.Fatalf("future cutoff: %d service calls", len(calls))
	}
	rec, calls = serveCleanup(t, map[string]any{keyBefore: "tomorrow"}, 0, nil)
	expectError(t, "malformed cutoff", rec, errInvalidBefore)
	if len(calls) != 0 {
		t.Fatalf("malformed cutoff: %d service calls", len(calls))
	}
	// A body that cannot be read is refused: falling back to the defaults
	// would remove more than was asked.
	rec, calls = serveCleanup(t, map[string]any{"limit": "ten"}, 0, nil)
	expectCode(t, "malformed limit", rec, domain.ErrInvalidRequest)
	if len(calls) != 0 {
		t.Fatalf("malformed limit: %d service calls", len(calls))
	}
}

func TestCleanupControllerReportsAStorageFailure(t *testing.T) {
	rec, _ := serveCleanup(t, map[string]any{}, 0, errors.New("storage unavailable"))
	expectError(t, "storage failure", rec, domain.ErrInternal)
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

// leaseRoutes are the lease-holder routes the scheduler serves, with a body
// each accepts.
func leaseRoutes() map[string]struct {
	handle func(leaseHolder) gin.HandlerFunc
	body   map[string]any
} {
	return map[string]struct {
		handle func(leaseHolder) gin.HandlerFunc
		body   map[string]any
	}{
		"heartbeat": {func(s leaseHolder) gin.HandlerFunc { return NewHeartbeatController(s).Handle }, map[string]any{"extendSeconds": 30}},
		"progress":  {func(s leaseHolder) gin.HandlerFunc { return NewProgressController(s).Handle }, map[string]any{"progress": 1}},
		"abandon":   {func(s leaseHolder) gin.HandlerFunc { return NewAbandonController(s).Handle }, map[string]any{}},
		"nack":      {func(s leaseHolder) gin.HandlerFunc { return NewNackController(s).Handle }, map[string]any{"delaySeconds": 0}},
		"defer":     {func(s leaseHolder) gin.HandlerFunc { return NewDeferController(s).Handle }, map[string]any{"delaySeconds": 0}},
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

// TestLeaseHolderRoutesShareOneSetOfAnswers: the scheduler reports a task of
// another tenant with the error of an unknown task, and every lease-holder
// route, the result route included, answers the same error in the same way.
func TestLeaseHolderRoutesShareOneSetOfAnswers(t *testing.T) {
	for _, tc := range []struct {
		err    error
		want   *domain.Error
		status int
	}{
		{domain.ErrTaskNotFound, domain.ErrTaskNotFound, http.StatusNotFound},
		{domain.ErrTaskNotInProgress, domain.ErrTaskNotInProgress, http.StatusConflict},
		{domain.ErrNotLeaseOwner, domain.ErrNotLeaseOwner, http.StatusForbidden},
		{fmt.Errorf("commit: %w", domain.ErrOutcomeUnknown), domain.ErrOutcomeUnknown, http.StatusGatewayTimeout},
		{errors.New("pebble: disk on fire"), domain.ErrInternal, http.StatusInternalServerError},
	} {
		for op, route := range leaseRoutes() {
			rec, _ := leaseRoute(t, route.handle, route.body, tc.err)
			expectError(t, op, rec, tc.want)
			if rec.Code != tc.status {
				t.Fatalf("%s: %v answered with %d, want %d", op, tc.err, rec.Code, tc.status)
			}
		}
		svc := &mockResultsService{submitFunc: func(context.Context, string, domain.SubmitResultRequest) (*domain.ResultRecord, error) {
			return nil, tc.err
		}}
		c, rec := newTestContext(t, jsonBody(t, map[string]any{keyStatus: "COMPLETED", keyResult: map[string]any{}}))
		c.Params = gin.Params{{Key: "id", Value: scopeTaskID}}
		c.Set("tenantID", scopeTenant)
		setWorkerClaims(c, scopeWorkerID, []string{"*"})
		NewSubmitResultController(svc).Handle(c)
		expectError(t, "result", rec, tc.want)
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
	NewBatchSubmitResultController(svc, testLimits).Handle(c)
	if rec.Code != http.StatusOK || len(seen) != 3 {
		t.Fatalf("batch: status %d, %d submissions, body %s", rec.Code, len(seen), rec.Body.String())
	}
	for i, req := range seen {
		if req.WorkerID != scopeWorkerID || req.TenantID != scopeTenant {
			t.Fatalf("submission %d ran as worker %q of tenant %q; want %q of %q", i, req.WorkerID, req.TenantID, scopeWorkerID, scopeTenant)
		}
	}
}
