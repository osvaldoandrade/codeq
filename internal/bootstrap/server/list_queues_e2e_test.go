package server

import (
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// pathQueueList asks for the queues in the form that v0.9.0 always answers with.
const pathQueueList = pathAdminQueues + "?format=list"

// queueList reads a list of queues to its last page, and returns the entries in the
// order they came in.
func (s *bindingSuite) queueList(token, path string, limit int) []map[string]any {
	s.t.Helper()
	all, cursor := []map[string]any{}, ""
	for {
		page := s.call(http.MethodGet, path+"&limit="+strconv.Itoa(limit)+"&cursor="+url.QueryEscape(cursor), token, nil)
		s.expect(page, http.StatusOK, "", "a page of the queues")
		queues, _ := page.body["queues"].([]any)
		if len(queues) > limit {
			s.t.Fatalf("a page of %d queues, asked for %d", len(queues), limit)
		}
		for _, q := range queues {
			entry, _ := q.(map[string]any)
			all = append(all, entry)
		}
		var more bool
		if cursor, more = page.body["nextCursor"].(string); !more {
			return all
		}
	}
}

// TestListQueuesE2E: the list has a queue in each state it can be in, with the same
// answer that the route of the queue gives, on pages of every size. The queues of
// another tenant are in the list of an operator only.
func TestListQueuesE2E(t *testing.T) {
	const mail, render, idle, done = "list-mail", "LIST_RENDER", "list-idle", "list-done"
	s := newBindingSuite(t)
	admin, producer, worker := s.adminToken(isoTenantA), s.producerToken(isoTenantA), s.workerToken(isoTenantA, "list-worker")
	create := func(command string, fields map[string]any) {
		t.Helper()
		body := map[string]any{keyCommand: command, keyPayload: 1}
		maps.Copy(body, fields)
		s.expect(s.call(http.MethodPost, pathTasks, producer, body), http.StatusAccepted, "", "create "+command)
	}
	claim := func(command string) string {
		t.Helper()
		r := s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}})
		s.expect(r, http.StatusOK, "", "claim "+command)
		id, _ := r.body[keyID].(string)
		return id
	}
	if empty := s.call(http.MethodGet, pathQueueList, admin, nil); empty.raw != `{"queues":[]}` {
		t.Fatalf("the list of a tenant without queues: %d %s", empty.status, empty.raw)
	}

	create(render, map[string]any{keyMaxAttempts: 1})
	s.expect(s.call(http.MethodPost, pathTasks+"/"+claim(render)+"/nack", worker, map[string]any{fwdDelay: 0}), http.StatusOK, "", "nack")
	create(render, nil)
	claim(render)
	create(render, map[string]any{keyDelay: 3600})
	for _, priority := range []int{0, 7, 0} {
		create(render, map[string]any{"priority": priority})
	}
	create(done, nil)
	s.expect(s.call(http.MethodPost, pathTasks+"/"+claim(done)+"/result", worker, map[string]any{"status": "COMPLETED", "result": map[string]any{}}), http.StatusOK, "", "result")
	create(mail, nil)
	s.createTask(s.producerToken(isoTenantB), render)
	s.createTask(s.producerToken(isoTenantB), mail)
	for _, command := range []string{render, idle} {
		s.expect(s.call(http.MethodPost, pathAdminQueues+"/"+command+"/pause", admin, map[string]any{keyReason: "bad deploy"}), http.StatusOK, "", "pause "+command)
	}

	// alone is what the route of a queue answers, which the list has to repeat.
	alone := func(tenant, command string) map[string]any {
		t.Helper()
		r := s.call(http.MethodGet, pathAdminQueues+"/"+command, s.adminToken(tenant), nil)
		s.expect(r, http.StatusOK, "", "the queue "+command)
		return r.body
	}
	ofA := []map[string]any{alone(isoTenantA, "list-idle"), alone(isoTenantA, "list-mail"), alone(isoTenantA, "list_render")}
	for _, limit := range []int{1, 2, 3, 500} {
		if got := s.queueList(admin, pathQueueList, limit); !reflect.DeepEqual(got, ofA) {
			t.Errorf("pages of %d queues:\n%v, want\n%v", limit, got, ofA)
		}
	}
	for field, want := range map[string]any{
		"command": "list_render", "ready": 3.0, "delayed": 1.0, "inProgress": 1.0, "dlq": 1.0, "inFlight": 1.0, keyPaused: true, "pauseReason": "bad deploy",
		"readyByPriority": []any{map[string]any{"priority": 7.0, "count": 1.0}, map[string]any{"priority": 0.0, "count": 2.0}},
	} {
		if got := ofA[2][field]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s is %v, want %v", field, got, want)
		}
	}

	everyone := []map[string]any{}
	for _, q := range []struct{ tenant, command string }{
		{isoTenantA, "list-idle"}, {isoTenantA, "list-mail"}, {isoTenantA, "list_render"}, {isoTenantB, "list-mail"}, {isoTenantB, "list_render"},
	} {
		entry := alone(q.tenant, q.command)
		entry["tenantId"] = q.tenant
		everyone = append(everyone, entry)
	}
	operator := s.scopedToken("platform", []string{auth.ScopeOperator}, nil)
	for _, limit := range []int{2, 500} {
		if got := s.queueList(operator, pathQueueList+"&allTenants=true", limit); !reflect.DeepEqual(got, everyone) {
			t.Errorf("the queues of every tenant on pages of %d:\n%v, want\n%v", limit, got, everyone)
		}
	}
	s.expect(s.call(http.MethodGet, pathQueueList+"&allTenants=true", admin, nil), http.StatusForbidden, domain.ErrForbidden.Code, "every tenant as an administrator of one")

	// Who does not ask for the list gets the answer of v0.7.0.
	counts := map[string]any{
		"codeq:q:list-idle:tenant-a:paused": 1.0, "codeq:q:list-mail:tenant-a:pending:0": 1.0, "codeq:q:list_render:tenant-a:paused": 1.0,
		"codeq:q:list_render:tenant-a:pending:0": 2.0, "codeq:q:list_render:tenant-a:pending:7": 1.0, "codeq:q:list_render:tenant-a:delayed": 1.0,
		"codeq:q:list_render:tenant-a:inprog": 1.0, "codeq:q:list_render:tenant-a:dlq": 1.0,
	}
	if got := s.call(http.MethodGet, pathAdminQueues, admin, nil); !reflect.DeepEqual(got.body, counts) {
		t.Errorf("without a format: %d %s, want %v", got.status, got.raw, counts)
	}
}

// TestListQueuesRefusesE2E: a parameter with a value that the list cannot use, or that
// the answer without a list would leave out, is refused.
func TestListQueuesRefusesE2E(t *testing.T) {
	s := newBindingSuite(t)
	admin := s.adminToken(isoTenantA)
	for _, query := range []string{
		"?format=json", "?format=LIST", "?format=json&limit=2", "?limit=2", "?cursor=bm9wZQ",
		"?format=list&limit=501", "?format=list&limit=-1", "?format=list&limit=many", "?format=list&cursor=bm9wZQ", "?format=list&cursor=%25",
	} {
		s.expect(s.call(http.MethodGet, pathAdminQueues+query, admin, nil), http.StatusBadRequest, domain.ErrInvalidRequest.Code, query)
	}
}
