package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Access-security finding 7 (CFP-122 contracts §8): a producer whose grant
// does not name a reserved cf- command exactly never creates it, on any
// create path. codeq:admin is no exception: Tikti issues it to tenant
// workloads (the legacy producer exchange), so it is not a platform grant.

type createRecorder struct{ commands []domain.Command }

func (r *createRecorder) service() *mockSchedulerService {
	return &mockSchedulerService{createFunc: func(_ context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, _ string, _ string, _ string, _ time.Time, _ int, tenant string) (*domain.Task, error) {
		r.commands = append(r.commands, cmd)
		return &domain.Task{ID: "t-" + string(cmd), Command: cmd, TenantID: tenant, Status: domain.StatusPending}, nil
	}}
}

// setProducerClaims places producer claims the way AuthMiddleware does.
func setProducerClaims(c *gin.Context, claims *auth.Claims) {
	c.Set("userClaims", claims)
	c.Set("tenantID", "local-tenant")
}

// producerGrants are the non-naming producer grants: the wildcard, the
// Tikti legacy codeq:admin producer token (no event types) and a static
// ADMIN role.
func producerGrants() map[string]*auth.Claims {
	return map[string]*auth.Claims{
		"wildcard":     {Subject: "legacy", EventTypes: []string{"*"}, Raw: map[string]any{"tid": "local-tenant"}},
		"legacy admin": {Subject: "codefoundry:workload:x", Scopes: []string{"codeq:admin"}, Raw: map[string]any{"tid": "local-tenant"}},
		"role admin":   {Subject: "producer-dev", Raw: map[string]any{"role": "ADMIN", "tenantId": "local-tenant"}},
		"other name":   {Subject: "logs", EventTypes: []string{"cf-logs"}, Raw: map[string]any{"tid": "local-tenant"}},
	}
}

func reservedCreateBodies() []map[string]any {
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return []map[string]any{
		{keyCommand: "cf-communications", keyPayload: 1},
		{keyCommand: "CF-Communications", keyPayload: 1},
		{keyCommand: " cf-communications ", keyPayload: 1},
		{keyCommand: "cf-communications", keyPayload: 1, "delaySeconds": 30},
		{keyCommand: "cf-communications", keyPayload: 1, "runAt": future},
	}
}

func assertRefused(t *testing.T, label string, code int, body []byte, rec *createRecorder) {
	t.Helper()
	var got map[string]any
	_ = json.Unmarshal(body, &got)
	if code != http.StatusForbidden || got["error"] != "event_type_not_allowed" || len(rec.commands) != 0 {
		t.Fatalf("%s: status=%d body=%s created=%v, want 403 event_type_not_allowed and nothing created", label, code, body, rec.commands)
	}
}

func TestCreateTask_NonNamingGrantCannotCreateReservedCommand(t *testing.T) {
	for name, claims := range producerGrants() {
		for _, body := range reservedCreateBodies() {
			rec := &createRecorder{}
			c, w := newTestContext(t, jsonBody(t, body))
			setProducerClaims(c, claims)
			NewCreateTaskController(rec.service()).Handle(c)
			assertRefused(t, name+" "+body[keyCommand].(string), w.Code, w.Body.Bytes(), rec)
		}
	}
}

func TestCreateTask_MissingClaimsCannotCreateReservedCommand(t *testing.T) {
	rec := &createRecorder{}
	c, w := newTestContext(t, jsonBody(t, map[string]any{keyCommand: "cf-logs", keyPayload: 1}))
	NewCreateTaskController(rec.service()).Handle(c)
	assertRefused(t, "no claims", w.Code, w.Body.Bytes(), rec)
}

func TestCreateTask_NamingGrantStillCreatesReservedCommand(t *testing.T) {
	for _, cmd := range []string{"cf-logs", "cf-communications"} {
		rec := &createRecorder{}
		c, w := newTestContext(t, jsonBody(t, map[string]any{keyCommand: cmd, keyPayload: 1}))
		setProducerClaims(c, &auth.Claims{Subject: "platform", EventTypes: []string{cmd}})
		NewCreateTaskController(rec.service()).Handle(c)
		if w.Code != http.StatusAccepted || len(rec.commands) != 1 || string(rec.commands[0]) != cmd {
			t.Fatalf("%s: status=%d created=%v, want 202", cmd, w.Code, rec.commands)
		}
	}
}

func TestCreateTask_PublishBindingStillCreatesReservedCommand(t *testing.T) {
	rec := &createRecorder{}
	c, w := newTestContext(t, jsonBody(t, map[string]any{keyCommand: "cf-communications", keyPayload: 1}))
	scope := &authclaims.BindingScope{Policy: authclaims.PolicyPublish, TenantID: bindingTenant, EventType: "cf-communications", TopicID: bindingTenant + ".cf-communications", Subject: testSubject}
	c.Set("userClaims", &auth.Claims{Subject: testSubject, EventTypes: []string{"cf-communications"}})
	withScope(c, scope)
	NewCreateTaskController(rec.service()).Handle(c)
	if w.Code != http.StatusAccepted || len(rec.commands) != 1 {
		t.Fatalf("status=%d created=%v body=%s, want 202", w.Code, rec.commands, w.Body.String())
	}
}

func TestCreateTask_NonNamingGrantStillCreatesOrdinaryCommands(t *testing.T) {
	for name, claims := range producerGrants() {
		rec := &createRecorder{}
		c, w := newTestContext(t, jsonBody(t, map[string]any{keyCommand: "GENERATE_MASTER", keyPayload: 1}))
		setProducerClaims(c, claims)
		NewCreateTaskController(rec.service()).Handle(c)
		if w.Code != http.StatusAccepted || len(rec.commands) != 1 {
			t.Fatalf("%s: status=%d created=%v, want 202", name, w.Code, rec.commands)
		}
	}
}

func TestBatchCreateTask_ReservedItemRefusesWholeBatch(t *testing.T) {
	for name, claims := range producerGrants() {
		rec := &createRecorder{}
		items := []any{
			map[string]any{keyCommand: "GENERATE_MASTER", keyPayload: 1},
			map[string]any{keyCommand: "topic-a", keyPayload: 1},
			map[string]any{keyCommand: "Cf-Communications", keyPayload: 1, "delaySeconds": 5},
		}
		c, w := newTestContext(t, jsonBody(t, map[string]any{keyTasks: items}))
		setProducerClaims(c, claims)
		NewBatchCreateTaskController(rec.service(), testLimits).Handle(c)
		assertRefused(t, name, w.Code, w.Body.Bytes(), rec)
		var got map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if got["index"] != float64(2) {
			t.Fatalf("%s: body=%s, want index 2", name, w.Body.String())
		}
	}
}

func TestBatchCreateTask_NamingGrantStillCreatesReservedCommand(t *testing.T) {
	rec := &createRecorder{}
	items := []any{
		map[string]any{keyCommand: "cf-logs", keyPayload: 1},
		map[string]any{keyCommand: "GENERATE_MASTER", keyPayload: 1},
	}
	c, w := newTestContext(t, jsonBody(t, map[string]any{keyTasks: items}))
	setProducerClaims(c, &auth.Claims{Subject: "logs", EventTypes: []string{"cf-logs"}})
	NewBatchCreateTaskController(rec.service(), testLimits).Handle(c)
	if w.Code != http.StatusOK || len(rec.commands) != 2 {
		t.Fatalf("status=%d created=%v, want 200 with both", w.Code, rec.commands)
	}
}
