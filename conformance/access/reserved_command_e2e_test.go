package access

import (
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// Access-security finding 7 (CFP-122 contracts §8), end to end through the
// JWKS validator: identity provider's tenant-scoped legacy codeq:admin producer token
// creates no reserved cf- command on any HTTP create path, while the Publish
// binding token that names the command still creates it.
func TestReservedCommandCreateRefusedForTenantAdminToken(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	admin := s.AdminToken("acme")
	body := map[string]any{"command": "cf-communications", "payload": map[string]any{"k": "v"}}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", admin, body), http.StatusForbidden, "event_type_not_allowed", "admin create")
	delayed := map[string]any{"command": "CF-Communications", "payload": map[string]any{"k": "v"}, "delaySeconds": 60}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", admin, delayed), http.StatusForbidden, "event_type_not_allowed", "admin delayed create")
	batch := map[string]any{"tasks": []any{
		map[string]any{"command": "ordinary", "payload": 1},
		map[string]any{"command": "cf-logs", "payload": 1},
	}}
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", admin, batch)
	s.Expect(r, http.StatusForbidden, "event_type_not_allowed", "admin batch create")
	if r.Body["index"] != float64(1) {
		t.Fatalf("admin batch: body %s, want index 1", r.Raw)
	}
	schedule := map[string]any{"cron": "@hourly", "command": "cf-communications"}
	s.Expect(s.Call(http.MethodPut, "/v1/codeq/admin/schedules/forge", admin, schedule), http.StatusForbidden, "event_type_not_allowed", "admin schedule")

	// The refused batch's ordinary item was not created either; an
	// ordinary create by the same token still is.
	ready := func() int {
		queue := s.Call(http.MethodGet, "/v1/codeq/admin/queues/ordinary/tasks?state=ready", admin, nil)
		s.Expect(queue, http.StatusOK, "", "list ordinary")
		tasks, _ := queue.Body["tasks"].([]any)
		return len(tasks)
	}
	if n := ready(); n != 0 {
		t.Fatalf("refused batch enqueued %d tasks", n)
	}
	s.CreateTask(admin, "ordinary")
	if n := ready(); n != 1 {
		t.Fatalf("ordinary create: %d ready, want 1", n)
	}
	publish := s.BindingToken("Publish", "acme", "cf-communications", "communications", nil)
	s.CreateTask(publish, "cf-communications")
}
