package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	keyIdempotency   = "idempotencyKey"
	clientKey        = "order-42"
	conflictBody     = `{"error":"idempotency_conflict"}`
	secretPayload    = "secret"
	namespacedClient = bindingTenant + "\x00" + topicA + "\x00" + clientKey
	tenantClient     = bindingTenant + "\x00" + clientKey
)

// recordingScheduler captures the storage idempotency key and answers with
// the configured task or error.
func recordingScheduler(seen *string, task *domain.Task, err error) *mockSchedulerService {
	return &mockSchedulerService{createFunc: func(_ context.Context, _ domain.Command, _ string, _ int, _ string, _ int, key string, _ string, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
		*seen = key
		return task, err
	}}
}

func TestStorageIdempotencyKeyFormat(t *testing.T) {
	scope := publishScope()
	if got := storageIdempotencyKey(scope, bindingTenant, clientKey); got != namespacedClient {
		t.Fatalf("binding key = %q, want %q", got, namespacedClient)
	}
	other := publishScope()
	other.EventType = topicB
	if storageIdempotencyKey(scope, bindingTenant, clientKey) == storageIdempotencyKey(other, bindingTenant, clientKey) {
		t.Fatal("two topics of one tenant share a namespace")
	}
	// Every other token kind is scoped by its tenant (ADR 0018 rule 3).
	if got := storageIdempotencyKey(nil, bindingTenant, clientKey); got != tenantClient {
		t.Fatalf("tenant key = %q, want %q", got, tenantClient)
	}
	if storageIdempotencyKey(nil, bindingTenant, clientKey) == storageIdempotencyKey(nil, otherTenant, clientKey) {
		t.Fatal("two tenants share a stored key")
	}
	// A binding token is scoped by the tenant in its scope, never by another.
	if got := storageIdempotencyKey(scope, otherTenant, clientKey); got != namespacedClient {
		t.Fatalf("binding key with another context tenant = %q, want %q", got, namespacedClient)
	}
	for name, got := range map[string]string{"binding": storageIdempotencyKey(scope, bindingTenant, ""), "tenant": storageIdempotencyKey(nil, bindingTenant, "")} {
		if got != "" {
			t.Fatalf("%s: empty key = %q, want empty", name, got)
		}
	}
}

// TestCreateTaskScopesTheKeyByTenant: the stored key carries the tenant of
// the token for every token kind, and the event type for a binding token.
func TestCreateTaskScopesTheKeyByTenant(t *testing.T) {
	var seen string
	body := map[string]any{keyCommand: topicA, keyPayload: 1, keyIdempotency: clientKey}
	c, rec := newTestContext(t, jsonBody(t, body))
	withScope(c, publishScope())
	NewCreateTaskController(recordingScheduler(&seen, ownTask("t"), nil)).Handle(c)
	if rec.Code != http.StatusAccepted || seen != namespacedClient {
		t.Fatalf("binding: status %d key %q", rec.Code, seen)
	}
	c, rec = newTestContext(t, jsonBody(t, body))
	c.Set("tenantID", bindingTenant)
	NewCreateTaskController(recordingScheduler(&seen, ownTask("t"), nil)).Handle(c)
	if rec.Code != http.StatusAccepted || seen != tenantClient {
		t.Fatalf("tenant token: status %d key %q, want %q", rec.Code, seen, tenantClient)
	}
	c, rec = newTestContext(t, jsonBody(t, body))
	c.Set("tenantID", otherTenant)
	NewCreateTaskController(recordingScheduler(&seen, &domain.Task{ID: "t2", TenantID: otherTenant, Command: topicA}, nil)).Handle(c)
	if rec.Code != http.StatusAccepted || seen != otherTenant+"\x00"+clientKey {
		t.Fatalf("another tenant: status %d key %q", rec.Code, seen)
	}
}

func TestCreateTaskRejectsNULInIdempotencyKey(t *testing.T) {
	for name, binding := range map[string]bool{"binding": true, "legacy": false} {
		called := ""
		c, rec := newTestContext(t, jsonBody(t, map[string]any{keyCommand: topicA, keyPayload: 1, keyIdempotency: bindingTenant + "\x00" + topicA + "\x00k"}))
		if binding {
			withScope(c, publishScope())
		}
		NewCreateTaskController(recordingScheduler(&called, ownTask("t"), nil)).Handle(c)
		if rec.Code != http.StatusBadRequest || called != "" || !bodyHasError(t, rec, errInvalidIdempotency) {
			t.Fatalf("%s: status %d called %q body %s", name, rec.Code, called, rec.Body.String())
		}
	}
}

func TestCreateTaskIdempotencyConflictHasNoBody(t *testing.T) {
	cases := map[string]struct {
		binding bool
		task    *domain.Task
		err     error
	}{
		"repository conflict, legacy":  {false, nil, domain.ErrIdempotencyConflict},
		"repository conflict, binding": {true, nil, domain.ErrIdempotencyConflict},
		"binding got other topic":      {true, &domain.Task{ID: "t", TenantID: bindingTenant, Command: topicB, Payload: secretPayload}, nil},
		"binding got other tenant":     {true, &domain.Task{ID: "t", TenantID: otherTenant, Command: topicA, Payload: secretPayload}, nil},
	}
	for name, tc := range cases {
		var seen string
		c, rec := newTestContext(t, jsonBody(t, map[string]any{keyCommand: topicA, keyPayload: 1, keyIdempotency: clientKey}))
		if tc.binding {
			withScope(c, publishScope())
		} else {
			c.Set("tenantID", otherTenant)
		}
		NewCreateTaskController(recordingScheduler(&seen, tc.task, tc.err)).Handle(c)
		if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != conflictBody {
			t.Fatalf("%s: status %d body %s, want 409 %s", name, rec.Code, rec.Body.String(), conflictBody)
		}
	}
}

func TestBatchCreateIdempotency(t *testing.T) {
	keys := []string{}
	svc := &mockSchedulerService{createFunc: func(_ context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, key string, _ string, _ string, _ time.Time, _ int, tenant string) (*domain.Task, error) {
		keys = append(keys, key)
		if key == bindingTenant+"\x00"+topicA+"\x00taken" {
			return nil, domain.ErrIdempotencyConflict
		}
		return &domain.Task{ID: "t-" + key, Command: cmd, TenantID: tenant, Payload: secretPayload}, nil
	}}
	body := map[string]any{keyTasks: []any{
		map[string]any{keyCommand: topicA, keyPayload: 1, keyIdempotency: "fresh"},
		map[string]any{keyCommand: topicA, keyPayload: 1, keyIdempotency: "taken"},
		map[string]any{keyCommand: topicA, keyPayload: 1, keyIdempotency: "bad\x00key"},
		map[string]any{keyCommand: topicA, keyPayload: 1},
	}}
	c, rec := newTestContext(t, jsonBody(t, body))
	withScope(c, publishScope())
	NewBatchCreateTaskController(svc).Handle(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Results) != 4 {
		t.Fatalf("results: %v %s", err, rec.Body.String())
	}
	if out.Results[0]["task"] == nil {
		t.Fatalf("fresh key not created: %v", out.Results[0])
	}
	if out.Results[1]["error"] != codeIdempotencyConflict || out.Results[1]["task"] != nil {
		t.Fatalf("taken key: %v, want idempotency_conflict and no task", out.Results[1])
	}
	if out.Results[2]["error"] != errInvalidIdempotency || out.Results[2]["task"] != nil {
		t.Fatalf("NUL key: %v", out.Results[2])
	}
	want := []string{bindingTenant + "\x00" + topicA + "\x00fresh", bindingTenant + "\x00" + topicA + "\x00taken", ""}
	if strings.Join(keys, "|") != strings.Join(want, "|") {
		t.Fatalf("storage keys = %q, want %q", keys, want)
	}
}

// TestBatchCreateScopesEveryKeyByTenant: every item of a batch stores its
// key under the tenant of the token, and an item without a key stores none.
func TestBatchCreateScopesEveryKeyByTenant(t *testing.T) {
	var keys []string
	svc := &mockSchedulerService{createFunc: func(_ context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, key string, _ string, _ string, _ time.Time, _ int, tenant string) (*domain.Task, error) {
		keys = append(keys, key)
		return &domain.Task{ID: "t-" + key, Command: cmd, TenantID: tenant}, nil
	}}
	body := map[string]any{keyTasks: []any{
		map[string]any{keyCommand: topicA, keyPayload: 1, keyIdempotency: "first"},
		map[string]any{keyCommand: topicB, keyPayload: 1, keyIdempotency: "second"},
		map[string]any{keyCommand: topicA, keyPayload: 1, keyIdempotency: otherTenant + "\x00first"},
		map[string]any{keyCommand: topicA, keyPayload: 1},
	}}
	c, rec := newTestContext(t, jsonBody(t, body))
	c.Set("tenantID", bindingTenant)
	NewBatchCreateTaskController(svc).Handle(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	want := []string{bindingTenant + "\x00first", bindingTenant + "\x00second", ""}
	if strings.Join(keys, "|") != strings.Join(want, "|") {
		t.Fatalf("stored keys = %q, want %q", keys, want)
	}
	if !bodyContains(rec, errInvalidIdempotency) {
		t.Fatalf("the item whose key holds NUL was not refused: %s", rec.Body.String())
	}
}
