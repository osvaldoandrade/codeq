package access

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

const keyDeleted = "deleted"

func TestAdminQueueListIsTenantScopedE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	adminA, adminB := s.AdminToken("tenant-a"), s.AdminToken("tenant-b")
	s.CreateTask(s.ProducerToken("tenant-a"), "iso-render")
	s.CreateTask(s.ProducerToken("tenant-a"), "iso-render")
	s.CreateTask(s.ProducerToken("tenant-b"), "iso-render")
	s.CreateTask(s.ProducerToken("tenant-b"), "iso-billing")

	if a := readyQueues(s, adminA, ""); !slices.Equal(a, []string{"iso-render 2"}) {
		t.Fatalf("tenant A sees %q, want only its own queue", a)
	}
	if b := readyQueues(s, adminB, ""); !slices.Equal(b, []string{"iso-billing 1", "iso-render 1"}) {
		t.Fatalf("tenant B sees %q, want only its own two queues", b)
	}
	// A tenant without tasks gets the empty list, whatever the others hold.
	empty := s.Call(http.MethodGet, "/v1/codeq/admin/queues", s.AdminToken("tenant-c"), nil)
	s.Expect(empty, http.StatusOK, "", "tenant C queue list")
	if empty.Raw != "{\"queues\":[]}" {
		t.Fatalf("a tenant without tasks sees %s", empty.Raw)
	}
}

func TestAdminCleanupIsTenantScopedE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	adminA, adminB := s.AdminToken("tenant-a"), s.AdminToken("tenant-b")
	workerA := s.WorkerToken("tenant-a", "worker-1")

	id := s.CreateTask(s.ProducerToken("tenant-a"), "iso-cleanup")
	claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", workerA, map[string]any{"commands": []string{"iso-cleanup"}})
	s.Expect(claimed, http.StatusOK, "", "claim")
	done := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", workerA, map[string]any{"status": "COMPLETED", "result": suite.OkResult})
	s.Expect(done, http.StatusOK, "", "result")

	// A cutoff later than now is refused for every tenant, and removes nothing.
	for name, before := range map[string]string{
		"next minute": time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"far future":  "2999-01-01T00:00:00Z",
	} {
		for tenant, admin := range map[string]string{"tenant-a": adminA, "tenant-b": adminB} {
			r := s.Call(http.MethodPost, "/v1/codeq/admin/tasks/cleanup", admin, map[string]any{"before": before, "limit": 1000})
			s.Expect(r, http.StatusBadRequest, "invalid_request", name+" as "+tenant)
		}
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/admin/tasks/cleanup", adminB, map[string]any{"before": "soon"}), http.StatusBadRequest, "invalid_request", "malformed cutoff")

	// A cutoff of now (the default) is accepted. The task is inside its
	// retention, so nothing is removed for its own tenant or for another.
	for tenant, admin := range map[string]string{"tenant-b": adminB, "tenant-a": adminA} {
		r := s.Call(http.MethodPost, "/v1/codeq/admin/tasks/cleanup", admin, map[string]any{"limit": 10})
		s.Expect(r, http.StatusOK, "", "cleanup as "+tenant)
		if r.Body[keyDeleted] != float64(0) || r.Body["limit"] != float64(10) {
			t.Fatalf("cleanup as %s answered %s", tenant, r.Raw)
		}
		before, _ := r.Body["before"].(string)
		if cutoff, err := time.Parse(time.RFC3339, before); err != nil || time.Since(cutoff) > time.Minute || cutoff.After(time.Now()) {
			t.Fatalf("cleanup as %s used cutoff %q, want now", tenant, before)
		}
	}
	task := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, adminA, nil)
	s.Expect(task, http.StatusOK, "", "finished task after cleanups")
	if task.Body["status"] != "COMPLETED" {
		t.Fatalf("finished task after cleanups: %s", task.Raw)
	}
	result := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", adminA, nil)
	s.Expect(result, http.StatusOK, "", "result after cleanups")
	if !strings.Contains(result.Raw, `"ok":true`) {
		t.Fatalf("result after cleanups: %s", result.Raw)
	}
}

// routeCall is a POST request to a route with a body that it accepts.
type routeCall struct {
	path string
	body map[string]any
}

// leaseRouteCalls are the calls of the lease-holder routes about the task id.
func leaseRouteCalls(id string) map[string]routeCall {
	done := map[string]any{"status": "COMPLETED", "result": suite.OkResult}
	return map[string]routeCall{
		"heartbeat":     {"/v1/codeq/tasks/" + id + "/heartbeat", map[string]any{"extendSeconds": 600}},
		"progress":      {"/v1/codeq/tasks/" + id + "/progress", map[string]any{"progress": map[string]any{"pct": 99}}},
		"abandon":       {"/v1/codeq/tasks/" + id + "/abandon", map[string]any{}},
		"nack":          {"/v1/codeq/tasks/" + id + "/nack", map[string]any{"delaySeconds": 0, "reason": "boom"}},
		"defer":         {"/v1/codeq/tasks/" + id + "/defer", map[string]any{"delaySeconds": 0, "reason": "busy"}},
		"result":        {"/v1/codeq/tasks/" + id + "/result", done},
		"batch results": {"/v1/codeq/tasks/batch/results", map[string]any{"results": []any{map[string]any{"taskId": id, "status": "COMPLETED", "result": suite.OkResult}}}},
	}
}

// TestLeaseHolderRoutesNeedTheTasksTenantE2E: a worker of another tenant
// that presents the lease holder's worker ID gets, on every lease-holder
// route, the answer of a task that does not exist, and changes nothing.
func TestLeaseHolderRoutesNeedTheTasksTenantE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	const worker = "worker-1"
	adminA := s.AdminToken("tenant-a")
	holder, other := s.WorkerToken("tenant-a", worker), s.WorkerToken("tenant-b", worker)

	id := s.CreateTask(s.ProducerToken("tenant-a"), "iso-lease")
	claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", holder, map[string]any{"commands": []string{"iso-lease"}, "leaseSeconds": 600})
	s.Expect(claimed, http.StatusOK, "", "claim")
	if claimed.Body["workerId"] != worker || claimed.Body["tenantId"] != "tenant-a" {
		t.Fatalf("claimed task: %s", claimed.Raw)
	}
	before := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, adminA, nil)
	s.Expect(before, http.StatusOK, "", "read before")

	missing := leaseRouteCalls("00000000-0000-4000-8000-00000000dead")
	for name, rc := range leaseRouteCalls(id) {
		got := s.Call(http.MethodPost, rc.path, other, rc.body)
		want := s.Call(http.MethodPost, missing[name].path, other, missing[name].body)
		s.ExpectSameAsMissing(got, id, want, "00000000-0000-4000-8000-00000000dead", name+" by the same worker ID of another tenant")
		if got.Status == http.StatusOK && name != "batch results" {
			t.Fatalf("%s was accepted: %s", name, got.Raw)
		}
	}
	after := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, adminA, nil)
	if after.Status != http.StatusOK || after.Raw != before.Raw {
		t.Fatalf("the task changed:\n before %s\n after  %s", before.Raw, after.Raw)
	}
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", adminA, nil), http.StatusNotFound, "not_found", "no result stored")

	// The holder keeps every operation.
	calls := leaseRouteCalls(id)
	for _, name := range []string{"heartbeat", "progress", "result"} {
		s.Expect(s.Call(http.MethodPost, calls[name].path, holder, calls[name].body), http.StatusOK, "", "holder "+name)
	}
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", adminA, nil), http.StatusOK, "", "the holder's result")
}

// TestRoleHeaderNeedsItsSettingE2E: the X-Role request header gives a token
// without a role nothing unless devAllowRoleHeader is set (ADR 0018 rule 7).
// The environment name, dev by default, does not turn it on.
func TestRoleHeaderNeedsItsSettingE2E(t *testing.T) {
	t.Parallel()
	const header, admin = "X-Role", "ADMIN"
	adminRoutes := []struct{ method, path string }{
		{http.MethodGet, "/v1/codeq/admin/queues"},
		{http.MethodGet, "/v1/codeq/admin/queues/iso-role"},
		{http.MethodGet, "/v1/codeq/admin/queues/iso-role/tasks?state=ready"},
		{http.MethodPost, "/v1/codeq/admin/tasks/cleanup"},
		{http.MethodGet, "/v1/codeq/admin/schedules"},
	}

	t.Run("off by default", func(t *testing.T) {
		s := suite.With(t, func(cfg *node.Settings) { cfg.Env = "dev" })
		producer := s.ProducerToken("tenant-a")
		for _, rc := range adminRoutes {
			r := s.CallWith(rc.method, rc.path, producer, map[string]any{}, header, admin)
			s.Expect(r, http.StatusForbidden, "forbidden", rc.method+" "+rc.path+" with the header")
		}
		// A token that is an administrator needs no header.
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/queues", s.AdminToken("tenant-a"), nil), http.StatusOK, "", "administrator token")
	})

	t.Run("on when set", func(t *testing.T) {
		s := suite.With(t, func(cfg *node.Settings) { cfg.DevAllowRoleHeader = true })
		producer := s.ProducerToken("tenant-a")
		for _, rc := range adminRoutes {
			r := s.CallWith(rc.method, rc.path, producer, map[string]any{}, header, admin)
			s.Expect(r, http.StatusOK, "", rc.method+" "+rc.path+" with the header")
			r = s.Call(rc.method, rc.path, producer, map[string]any{})
			s.Expect(r, http.StatusForbidden, "forbidden", rc.method+" "+rc.path+" without the header")
		}
		// The shortcut names a role; it does not change the tenant.
		s.CreateTask(s.ProducerToken("tenant-b"), "iso-role")
		queues := s.CallWith(http.MethodGet, "/v1/codeq/admin/queues", producer, nil, header, admin)
		s.Expect(queues, http.StatusOK, "", "queue list through the shortcut")
		if queues.Raw != "{\"queues\":[]}" {
			t.Fatalf("the shortcut showed queues of another tenant: %s", queues.Raw)
		}
	})
}
