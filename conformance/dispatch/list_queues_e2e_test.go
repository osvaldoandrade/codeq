package dispatch

import (
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestListQueuesE2E: the list has a queue in each state it can be in, with the same
// answer that the route of the queue gives, on pages of every size. The queues of
// another tenant are in the list of an operator only.
func TestListQueuesE2E(t *testing.T) {
	t.Parallel()
	const mail, render, idle, done = "list-mail", "LIST_RENDER", "list-idle", "list-done"
	s := suite.New(t)
	admin, producer, worker := s.AdminToken("tenant-a"), s.ProducerToken("tenant-a"), s.WorkerToken("tenant-a", "list-worker")
	create := func(command string, fields map[string]any) {
		t.Helper()
		body := map[string]any{"command": command, "payload": 1}
		maps.Copy(body, fields)
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", producer, body), http.StatusAccepted, "", "create "+command)
	}
	claim := func(command string) string {
		t.Helper()
		r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}})
		s.Expect(r, http.StatusOK, "", "claim "+command)
		id, _ := r.Body["id"].(string)
		return id
	}
	if empty := s.Call(http.MethodGet, "/v1/codeq/admin/queues", admin, nil); empty.Raw != "{\"queues\":[]}" {
		t.Fatalf("the list of a tenant without queues: %d %s", empty.Status, empty.Raw)
	}

	create(render, map[string]any{"maxAttempts": 1})
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+claim(render)+"/nack", worker, map[string]any{"delaySeconds": 0}), http.StatusOK, "", "nack")
	create(render, nil)
	claim(render)
	create(render, map[string]any{"delaySeconds": 3600})
	for _, priority := range []int{0, 7, 0} {
		create(render, map[string]any{"priority": priority})
	}
	create(done, nil)
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+claim(done)+"/result", worker, map[string]any{"status": "COMPLETED", "result": map[string]any{}}), http.StatusOK, "", "result")
	create(mail, nil)
	s.CreateTask(s.ProducerToken("tenant-b"), render)
	s.CreateTask(s.ProducerToken("tenant-b"), mail)
	for _, command := range []string{render, idle} {
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/admin/queues/"+command+"/pause", admin, map[string]any{"reason": "bad deploy"}), http.StatusOK, "", "pause "+command)
	}

	// alone is what the route of a queue answers, which the list has to repeat.
	alone := func(tenant, command string) map[string]any {
		t.Helper()
		r := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command, s.AdminToken(tenant), nil)
		s.Expect(r, http.StatusOK, "", "the queue "+command)
		return r.Body
	}
	ofA := []map[string]any{alone("tenant-a", "list-idle"), alone("tenant-a", "list-mail"), alone("tenant-a", "list_render")}
	for _, limit := range []int{1, 2, 3, 500} {
		if got := s.QueueList(admin, "", limit); !reflect.DeepEqual(got, ofA) {
			t.Errorf("pages of %d queues:\n%v, want\n%v", limit, got, ofA)
		}
	}
	for field, want := range map[string]any{
		"command": "list_render", "ready": 3.0, "delayed": 1.0, "inProgress": 1.0, "dlq": 1.0, "inFlight": 1.0, "paused": true, "pauseReason": "bad deploy",
		"readyByPriority": []any{map[string]any{"priority": 7.0, "count": 1.0}, map[string]any{"priority": 0.0, "count": 2.0}},
	} {
		if got := ofA[2][field]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s is %v, want %v", field, got, want)
		}
	}

	everyone := []map[string]any{}
	for _, q := range []struct{ tenant, command string }{
		{"tenant-a", "list-idle"}, {"tenant-a", "list-mail"}, {"tenant-a", "list_render"}, {"tenant-b", "list-mail"}, {"tenant-b", "list_render"},
	} {
		entry := alone(q.tenant, q.command)
		entry["tenantId"] = q.tenant
		everyone = append(everyone, entry)
	}
	operator := s.ScopedToken("platform", []string{"codeq:operator"}, nil)
	for _, limit := range []int{2, 500} {
		if got := s.QueueList(operator, "&allTenants=true", limit); !reflect.DeepEqual(got, everyone) {
			t.Errorf("the queues of every tenant on pages of %d:\n%v, want\n%v", limit, got, everyone)
		}
	}
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/queues?allTenants=true", admin, nil), http.StatusForbidden, domain.ErrForbidden.Code, "every tenant as an administrator of one")
}

// TestListQueuesTakesTheFormatOfOldClientsE2E: v0.8.0 answers with the list only to
// format=list, so the clients of v0.9.0 send it. They get the list, and no other value of the
// parameter gets it anything else.
func TestListQueuesTakesTheFormatOfOldClientsE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	admin := s.AdminToken("tenant-a")
	for _, command := range []string{"old-a", "old-b"} {
		s.CreateTask(s.ProducerToken("tenant-a"), command)
	}
	s.Node.Allow("format")
	for _, query := range []string{"", "limit=1", "limit=1&cursor=" + url.QueryEscape(nextCursor(s, admin, "/v1/codeq/admin/queues?limit=1"))} {
		want := s.Call(http.MethodGet, "/v1/codeq/admin/queues?"+query, admin, nil)
		s.Expect(want, http.StatusOK, "", "without a format, "+query)
		for _, format := range []string{"list", "LIST", "json", "", "list&format=json"} {
			if got := s.Call(http.MethodGet, "/v1/codeq/admin/queues?format="+format+"&"+query, admin, nil); got.Status != want.Status || got.Raw != want.Raw {
				t.Errorf("format=%s with %q: %d %s, want %s", format, query, got.Status, got.Raw, want.Raw)
			}
		}
	}
}

// nextCursor returns the cursor for the page after the one at path.
func nextCursor(s *suite.Suite, token, path string) string {
	s.T.Helper()
	page := s.Call(http.MethodGet, path, token, nil)
	cursor, _ := page.Body["nextCursor"].(string)
	if page.Status != http.StatusOK || cursor == "" {
		s.T.Fatalf("%s has no next page: %d %s", path, page.Status, page.Raw)
	}
	return cursor
}

// TestListQueuesRefusesE2E: a parameter with a value that the list cannot use is
// refused.
func TestListQueuesRefusesE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	admin := s.AdminToken("tenant-a")
	for _, query := range []string{"?limit=501", "?limit=-1", "?limit=many", "?cursor=bm9wZQ", "?cursor=%25"} {
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/queues"+query, admin, nil), http.StatusBadRequest, domain.ErrInvalidRequest.Code, query)
	}
}
