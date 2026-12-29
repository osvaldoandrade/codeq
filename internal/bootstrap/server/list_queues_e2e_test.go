package server

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	everyTenant = "&allTenants=true"
	noQueues    = `{"queues":[]}`
)

// queueList reads a list of queues to its last page, and returns the entries in the
// order they came in. more is empty, or parameters that begin with an "&".
func (s *bindingSuite) queueList(token, more string, limit int) []map[string]any {
	s.t.Helper()
	all, cursor := []map[string]any{}, ""
	for {
		page := s.call(http.MethodGet, pathAdminQueues+"?limit="+strconv.Itoa(limit)+"&cursor="+url.QueryEscape(cursor)+more, token, nil)
		s.expect(page, http.StatusOK, "", "a page of the queues")
		queues, _ := page.body["queues"].([]any)
		if len(queues) > limit {
			s.t.Fatalf("a page of %d queues, asked for %d", len(queues), limit)
		}
		for _, q := range queues {
			entry, _ := q.(map[string]any)
			all = append(all, entry)
		}
		var goesOn bool
		if cursor, goesOn = page.body["nextCursor"].(string); !goesOn {
			return all
		}
	}
}

// readyQueues lists queues and returns each as "<command> <ready tasks>", after its
// tenant when the list names that.
func (s *bindingSuite) readyQueues(token, more string) []string {
	s.t.Helper()
	ready := []string{}
	for _, q := range s.queueList(token, more, 500) {
		entry := fmt.Sprint(q[keyCommand], " ", q["ready"])
		if tenant, named := q["tenantId"]; named {
			entry = fmt.Sprint(tenant, " ", entry)
		}
		ready = append(ready, entry)
	}
	return ready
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
	if empty := s.call(http.MethodGet, pathAdminQueues, admin, nil); empty.raw != noQueues {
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
		if got := s.queueList(admin, "", limit); !reflect.DeepEqual(got, ofA) {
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
		if got := s.queueList(operator, everyTenant, limit); !reflect.DeepEqual(got, everyone) {
			t.Errorf("the queues of every tenant on pages of %d:\n%v, want\n%v", limit, got, everyone)
		}
	}
	s.expect(s.call(http.MethodGet, pathAdminQueues+"?allTenants=true", admin, nil), http.StatusForbidden, domain.ErrForbidden.Code, "every tenant as an administrator of one")
}

// TestListQueuesTakesTheFormatOfOldClientsE2E: v0.8.0 answers with the list only to
// format=list, so the clients of v0.9.0 send it. They get the list, and no other value of the
// parameter gets it anything else.
func TestListQueuesTakesTheFormatOfOldClientsE2E(t *testing.T) {
	s := newBindingSuite(t)
	admin := s.adminToken(isoTenantA)
	for _, command := range []string{"old-a", "old-b"} {
		s.createTask(s.producerToken(isoTenantA), command)
	}
	s.checked.Allow("format")
	for _, query := range []string{"", "limit=1", "limit=1&cursor=" + url.QueryEscape(s.nextCursor(admin, pathAdminQueues+"?limit=1"))} {
		want := s.call(http.MethodGet, pathAdminQueues+"?"+query, admin, nil)
		s.expect(want, http.StatusOK, "", "without a format, "+query)
		for _, format := range []string{"list", "LIST", "json", "", "list&format=json"} {
			if got := s.call(http.MethodGet, pathAdminQueues+"?format="+format+"&"+query, admin, nil); got.status != want.status || got.raw != want.raw {
				t.Errorf("format=%s with %q: %d %s, want %s", format, query, got.status, got.raw, want.raw)
			}
		}
	}
}

// nextCursor returns the cursor for the page after the one at path.
func (s *bindingSuite) nextCursor(token, path string) string {
	s.t.Helper()
	page := s.call(http.MethodGet, path, token, nil)
	cursor, _ := page.body["nextCursor"].(string)
	if page.status != http.StatusOK || cursor == "" {
		s.t.Fatalf("%s has no next page: %d %s", path, page.status, page.raw)
	}
	return cursor
}

// TestListQueuesRefusesE2E: a parameter with a value that the list cannot use is
// refused.
func TestListQueuesRefusesE2E(t *testing.T) {
	s := newBindingSuite(t)
	admin := s.adminToken(isoTenantA)
	for _, query := range []string{"?limit=501", "?limit=-1", "?limit=many", "?cursor=bm9wZQ", "?cursor=%25"} {
		s.expect(s.call(http.MethodGet, pathAdminQueues+query, admin, nil), http.StatusBadRequest, domain.ErrInvalidRequest.Code, query)
	}
}
