package tasks

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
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
