package server

import (
	"net/http"
	"testing"
)

// Access-security finding 7 (CFP-122 contracts §8), end to end through the
// JWKS validator: Tikti's tenant-scoped legacy codeq:admin producer token
// creates no reserved cf- command on any HTTP create path, while the Publish
// binding token that names the command still creates it.
func TestReservedCommandCreateRefusedForTenantAdminToken(t *testing.T) {
	s := newBindingSuite(t)
	admin := s.adminToken(tenantConveste)
	body := map[string]any{keyCommand: "cf-communications", keyPayload: map[string]any{"k": "v"}}
	s.expect(s.call(http.MethodPost, pathTasks, admin, body), http.StatusForbidden, "event_type_not_allowed", "admin create")
	delayed := map[string]any{keyCommand: "CF-Communications", keyPayload: map[string]any{"k": "v"}, "delaySeconds": 60}
	s.expect(s.call(http.MethodPost, pathTasks, admin, delayed), http.StatusForbidden, "event_type_not_allowed", "admin delayed create")
	batch := map[string]any{"tasks": []any{
		map[string]any{keyCommand: "ordinary", keyPayload: 1},
		map[string]any{keyCommand: "cf-logs", keyPayload: 1},
	}}
	r := s.call(http.MethodPost, pathTasks+"/batch", admin, batch)
	s.expect(r, http.StatusForbidden, "event_type_not_allowed", "admin batch create")
	if r.body["index"] != float64(1) {
		t.Fatalf("admin batch: body %s, want index 1", r.raw)
	}
	schedule := map[string]any{"cron": "@hourly", keyCommand: "cf-communications"}
	s.expect(s.call(http.MethodPut, "/v1/codeq/admin/schedules/forge", admin, schedule), http.StatusForbidden, "event_type_not_allowed", "admin schedule")

	// The refused batch's ordinary item was not created either; an
	// ordinary create by the same token still is.
	ready := func() int {
		queue := s.call(http.MethodGet, "/v1/codeq/admin/queues/ordinary/tasks?state=ready", admin, nil)
		s.expect(queue, http.StatusOK, "", "list ordinary")
		tasks, _ := queue.body["tasks"].([]any)
		return len(tasks)
	}
	if n := ready(); n != 0 {
		t.Fatalf("refused batch enqueued %d tasks", n)
	}
	s.createTask(admin, "ordinary")
	if n := ready(); n != 1 {
		t.Fatalf("ordinary create: %d ready, want 1", n)
	}
	publish := s.bindingToken(policyPublish, tenantConveste, "cf-communications", "communications", nil)
	s.createTask(publish, "cf-communications")
}
