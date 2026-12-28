package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The tenant-isolation e2e tests run the production router and hold one
// route each to ADR 0018. Every token is minted for a tenant by the suite's
// JWKS issuer, so two tenants meet on one server exactly as two customers do.

const (
	isoTenantA      = "tenant-a"
	isoTenantB      = "tenant-b"
	isoWorkerScopes = "codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result codeq:subscribe"
	pathAdminQueues = pathAdmin + "/queues"
	pathCleanup     = pathAdmin + "/tasks/cleanup"
	keyLimit        = "limit"
	keyBefore       = "before"
	keyDeleted      = "deleted"
)

// producerToken mints a producer token of tenant without any role or scope.
func (s *bindingSuite) producerToken(tenant string) string {
	now := time.Now().Unix()
	return s.sign(map[string]any{
		claimIssuer: bindingIssuer, claimAudience: producerAudience, claimSubject: "producer-of-" + tenant,
		"tid": tenant, claimIssuedAt: now - 5, claimExpiry: now + 295,
	})
}

// workerToken mints a worker token of tenant whose worker identity is
// subject. Two tenants may use the same subject: it is a label inside each.
func (s *bindingSuite) workerToken(tenant, subject string, eventTypes ...string) string {
	if len(eventTypes) == 0 {
		eventTypes = []string{"*"}
	}
	now := time.Now().Unix()
	return s.sign(map[string]any{
		claimIssuer: bindingIssuer, claimAudience: topicTestWorkerAudience, claimSubject: subject,
		"tid": tenant, claimScope: isoWorkerScopes, claimEventTypes: eventTypes,
		claimIssuedAt: now - 5, claimExpiry: now + 295,
	})
}

func TestAdminQueueListIsTenantScopedE2E(t *testing.T) {
	s := newBindingSuite(t)
	adminA, adminB := s.adminToken(isoTenantA), s.adminToken(isoTenantB)
	s.createTask(s.producerToken(isoTenantA), "iso-render")
	s.createTask(s.producerToken(isoTenantA), "iso-render")
	s.createTask(s.producerToken(isoTenantB), "iso-render")
	s.createTask(s.producerToken(isoTenantB), "iso-billing")

	a := s.call(http.MethodGet, pathAdminQueues, adminA, nil)
	s.expect(a, http.StatusOK, "", "tenant A queue list")
	if a.raw != `{"codeq:q:iso-render:tenant-a:pending:0":2}` {
		t.Fatalf("tenant A sees %s, want only its own queue", a.raw)
	}
	b := s.call(http.MethodGet, pathAdminQueues, adminB, nil)
	s.expect(b, http.StatusOK, "", "tenant B queue list")
	if len(b.body) != 2 || b.body["codeq:q:iso-render:tenant-b:pending:0"] != float64(1) || b.body["codeq:q:iso-billing:tenant-b:pending:0"] != float64(1) {
		t.Fatalf("tenant B sees %s, want only its own two queues", b.raw)
	}
	// A tenant without tasks gets the empty list, whatever the others hold.
	empty := s.call(http.MethodGet, pathAdminQueues, s.adminToken("tenant-c"), nil)
	s.expect(empty, http.StatusOK, "", "tenant C queue list")
	if empty.raw != `{}` {
		t.Fatalf("a tenant without tasks sees %s", empty.raw)
	}
}

func TestAdminCleanupIsTenantScopedE2E(t *testing.T) {
	s := newBindingSuite(t)
	adminA, adminB := s.adminToken(isoTenantA), s.adminToken(isoTenantB)
	workerA := s.workerToken(isoTenantA, "worker-1")

	id := s.createTask(s.producerToken(isoTenantA), "iso-cleanup")
	claimed := s.call(http.MethodPost, pathClaim, workerA, map[string]any{keyCommands: []string{"iso-cleanup"}})
	s.expect(claimed, http.StatusOK, "", "claim")
	done := s.call(http.MethodPost, pathTasks+"/"+id+"/result", workerA, map[string]any{keyStatus: statusCompleted, keyResult: okResult})
	s.expect(done, http.StatusOK, "", "result")

	// A cutoff later than now is refused for every tenant, and removes nothing.
	for name, before := range map[string]string{
		"next minute": time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"far future":  "2999-01-01T00:00:00Z",
	} {
		for tenant, admin := range map[string]string{isoTenantA: adminA, isoTenantB: adminB} {
			r := s.call(http.MethodPost, pathCleanup, admin, map[string]any{keyBefore: before, keyLimit: 1000})
			s.expect(r, http.StatusBadRequest, "invalid_request", name+" as "+tenant)
		}
	}
	s.expect(s.call(http.MethodPost, pathCleanup, adminB, map[string]any{keyBefore: "soon"}), http.StatusBadRequest, "invalid_request", "malformed cutoff")

	// A cutoff of now (the default) is accepted. The task is inside its
	// retention, so nothing is removed for its own tenant or for another.
	for tenant, admin := range map[string]string{isoTenantB: adminB, isoTenantA: adminA} {
		r := s.call(http.MethodPost, pathCleanup, admin, map[string]any{keyLimit: 10})
		s.expect(r, http.StatusOK, "", "cleanup as "+tenant)
		if r.body[keyDeleted] != float64(0) || r.body[keyLimit] != float64(10) {
			t.Fatalf("cleanup as %s answered %s", tenant, r.raw)
		}
		before, _ := r.body[keyBefore].(string)
		if cutoff, err := time.Parse(time.RFC3339, before); err != nil || time.Since(cutoff) > time.Minute || cutoff.After(time.Now()) {
			t.Fatalf("cleanup as %s used cutoff %q, want now", tenant, before)
		}
	}
	task := s.call(http.MethodGet, pathTasks+"/"+id, adminA, nil)
	s.expect(task, http.StatusOK, "", "finished task after cleanups")
	if task.body[keyStatus] != statusCompleted {
		t.Fatalf("finished task after cleanups: %s", task.raw)
	}
	result := s.call(http.MethodGet, pathTasks+"/"+id+"/result", adminA, nil)
	s.expect(result, http.StatusOK, "", "result after cleanups")
	if !strings.Contains(result.raw, `"ok":true`) {
		t.Fatalf("result after cleanups: %s", result.raw)
	}
}

// missingID is a task ID no test creates.
const missingID = "00000000-0000-4000-8000-00000000dead"

// expectSameAsMissing asserts that got, the answer for an object of another
// tenant named id, equals missing, the answer of the same call for an object
// that does not exist. An answer may repeat the ID it was asked about, so
// each ID is replaced by a placeholder before the comparison.
func (s *bindingSuite) expectSameAsMissing(got apiResult, id string, missing apiResult, missingID, label string) {
	s.t.Helper()
	a := strings.ReplaceAll(got.raw, id, "<id>")
	b := strings.ReplaceAll(missing.raw, missingID, "<id>")
	if got.status != missing.status || a != b {
		s.t.Fatalf("%s: %d %s; want the answer for a missing object: %d %s", label, got.status, got.raw, missing.status, missing.raw)
	}
}

// routeCall is a POST request to a route with a body that it accepts.
type routeCall struct {
	path string
	body map[string]any
}

// leaseRouteCalls are the calls of the lease-holder routes about the task id.
func leaseRouteCalls(id string) map[string]routeCall {
	done := map[string]any{keyStatus: statusCompleted, keyResult: okResult}
	return map[string]routeCall{
		"heartbeat":     {pathTasks + "/" + id + "/heartbeat", map[string]any{"extendSeconds": 600}},
		"progress":      {pathTasks + "/" + id + "/progress", map[string]any{"progress": map[string]any{"pct": 99}}},
		"abandon":       {pathTasks + "/" + id + "/abandon", map[string]any{}},
		"nack":          {pathTasks + "/" + id + "/nack", map[string]any{fwdDelay: 0, "reason": "boom"}},
		"defer":         {pathTasks + "/" + id + "/defer", map[string]any{fwdDelay: 0, "reason": "busy"}},
		"result":        {pathTasks + "/" + id + "/result", done},
		"batch results": {pathTasks + "/batch/results", map[string]any{keyResults: []any{map[string]any{"taskId": id, keyStatus: statusCompleted, keyResult: okResult}}}},
	}
}

// TestLeaseHolderRoutesNeedTheTasksTenantE2E: a worker of another tenant
// that presents the lease holder's worker ID gets, on every lease-holder
// route, the answer of a task that does not exist, and changes nothing.
func TestLeaseHolderRoutesNeedTheTasksTenantE2E(t *testing.T) {
	s := newBindingSuite(t)
	const worker = "worker-1"
	adminA := s.adminToken(isoTenantA)
	holder, other := s.workerToken(isoTenantA, worker), s.workerToken(isoTenantB, worker)

	id := s.createTask(s.producerToken(isoTenantA), "iso-lease")
	claimed := s.call(http.MethodPost, pathClaim, holder, map[string]any{keyCommands: []string{"iso-lease"}, "leaseSeconds": 600})
	s.expect(claimed, http.StatusOK, "", "claim")
	if claimed.body["workerId"] != worker || claimed.body[keyTenantID] != isoTenantA {
		t.Fatalf("claimed task: %s", claimed.raw)
	}
	before := s.call(http.MethodGet, pathTasks+"/"+id, adminA, nil)
	s.expect(before, http.StatusOK, "", "read before")

	missing := leaseRouteCalls(missingID)
	for name, rc := range leaseRouteCalls(id) {
		got := s.call(http.MethodPost, rc.path, other, rc.body)
		want := s.call(http.MethodPost, missing[name].path, other, missing[name].body)
		s.expectSameAsMissing(got, id, want, missingID, name+" by the same worker ID of another tenant")
		if got.status == http.StatusOK && name != "batch results" {
			t.Fatalf("%s was accepted: %s", name, got.raw)
		}
	}
	after := s.call(http.MethodGet, pathTasks+"/"+id, adminA, nil)
	if after.status != http.StatusOK || after.raw != before.raw {
		t.Fatalf("the task changed:\n before %s\n after  %s", before.raw, after.raw)
	}
	s.expect(s.call(http.MethodGet, pathTasks+"/"+id+"/result", adminA, nil), http.StatusNotFound, "not_found", "no result stored")

	// The holder keeps every operation.
	calls := leaseRouteCalls(id)
	for _, name := range []string{"heartbeat", "progress", "result"} {
		s.expect(s.call(http.MethodPost, calls[name].path, holder, calls[name].body), http.StatusOK, "", "holder "+name)
	}
	s.expect(s.call(http.MethodGet, pathTasks+"/"+id+"/result", adminA, nil), http.StatusOK, "", "the holder's result")
}

const pathSubscriptions = "/v1/codeq/workers/subscriptions"

// hookReceiver is a callback destination that counts what it receives. The
// server delivers a queue-ready notification inside the request that made a
// task ready, so a count read after that request returned is final.
type hookReceiver struct {
	url  string
	hits atomic.Int64
}

func newHookReceiver(t *testing.T) *hookReceiver {
	t.Helper()
	h := &hookReceiver{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		h.hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	h.url = server.URL
	return h
}

// subscribeE2E creates a subscription with token and returns its ID.
func (s *bindingSuite) subscribeE2E(token, callbackURL string, eventTypes ...string) string {
	s.t.Helper()
	body := map[string]any{"callbackUrl": callbackURL, "ttlSeconds": 600}
	if len(eventTypes) > 0 {
		body[claimEventTypes] = eventTypes
	}
	r := s.call(http.MethodPost, pathSubscriptions, token, body)
	s.expect(r, http.StatusOK, "", "subscribe")
	id, _ := r.body["subscriptionId"].(string)
	if id == "" {
		s.t.Fatalf("subscribe returned no id: %s", r.raw)
	}
	return id
}

// TestSubscriptionsAreTenantScopedE2E: a subscription belongs to the tenant
// of the token that created it. Only tasks of that tenant notify it, only
// that tenant renews it, and it covers only commands its token may claim.
func TestSubscriptionsAreTenantScopedE2E(t *testing.T) {
	s := newBindingSuite(t)
	const command = "iso-notify"
	hookA, hookB, hookNarrow := newHookReceiver(t), newHookReceiver(t), newHookReceiver(t)
	workerA, workerB := s.workerToken(isoTenantA, "worker-1"), s.workerToken(isoTenantB, "worker-1")
	producerA, producerB := s.producerToken(isoTenantA), s.producerToken(isoTenantB)
	expect := func(step string, wantA, wantB int64) {
		t.Helper()
		if hookA.hits.Load() != wantA || hookB.hits.Load() != wantB {
			t.Fatalf("%s: tenant A was notified %d times and tenant B %d; want %d and %d", step, hookA.hits.Load(), hookB.hits.Load(), wantA, wantB)
		}
	}

	subA := s.subscribeE2E(workerA, hookA.url, command)
	s.subscribeE2E(workerB, hookB.url, command)

	s.createTask(producerA, command)
	expect("a task of tenant A became ready", 1, 0)
	s.createTask(producerB, command)
	expect("a task of tenant B became ready", 1, 1)

	// Another tenant cannot renew, shorten or probe the subscription: it
	// gets the answer of an unknown one.
	missing := s.call(http.MethodPost, pathSubscriptions+"/"+missingID+"/heartbeat", workerB, map[string]any{"ttlSeconds": 1})
	foreign := s.call(http.MethodPost, pathSubscriptions+"/"+subA+"/heartbeat", workerB, map[string]any{"ttlSeconds": 1})
	s.expect(missing, http.StatusNotFound, "not_found", "heartbeat of an unknown subscription")
	s.expectSameAsMissing(foreign, subA, missing, missingID, "heartbeat of another tenant's subscription")
	s.expect(s.call(http.MethodPost, pathSubscriptions+"/"+subA+"/heartbeat", workerA, map[string]any{"ttlSeconds": 600}), http.StatusOK, "", "owner heartbeat")
	s.createTask(producerA, command)
	expect("tenant A is still subscribed", 2, 1)

	// The subscription covers only what its token may claim.
	narrow := s.workerToken(isoTenantA, "worker-2", command)
	for name, tc := range map[string]struct {
		token      string
		eventTypes []string
	}{
		"a command the grant does not name":  {narrow, []string{"iso-other"}},
		"a reserved command with a wildcard": {workerA, []string{"cf-logs"}},
	} {
		r := s.call(http.MethodPost, pathSubscriptions, tc.token, map[string]any{"callbackUrl": hookNarrow.url, claimEventTypes: tc.eventTypes})
		s.expect(r, http.StatusForbidden, "event_type_not_allowed", name)
	}
	// Without event types a token subscribes to the commands it names.
	s.subscribeE2E(narrow, hookNarrow.url)
	s.createTask(producerA, command)
	expect("a third task of tenant A became ready", 3, 1)
	if hookNarrow.hits.Load() != 1 {
		t.Fatalf("the subscription of the named grant was notified %d times, want 1", hookNarrow.hits.Load())
	}
	s.createTask(producerB, command)
	expect("a second task of tenant B became ready", 3, 2)
	if hookNarrow.hits.Load() != 1 {
		t.Fatalf("a task of tenant B notified a subscription of tenant A (%d notifications)", hookNarrow.hits.Load())
	}
}

// TestRoleHeaderNeedsItsSettingE2E: the X-Role request header gives a token
// without a role nothing unless devAllowRoleHeader is set (ADR 0018 rule 7).
// The environment name, dev by default, does not turn it on.
func TestRoleHeaderNeedsItsSettingE2E(t *testing.T) {
	const header, admin = "X-Role", "ADMIN"
	adminRoutes := []struct{ method, path string }{
		{http.MethodGet, pathAdminQueues},
		{http.MethodGet, pathAdminQueues + "/iso-role"},
		{http.MethodGet, pathAdminQueues + "/iso-role/tasks?state=ready"},
		{http.MethodPost, pathCleanup},
		{http.MethodGet, pathAdmin + "/schedules"},
	}

	t.Run("off by default", func(t *testing.T) {
		s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Env = "dev" })
		producer := s.producerToken(isoTenantA)
		for _, rc := range adminRoutes {
			r := s.callWith(rc.method, rc.path, producer, map[string]any{}, header, admin)
			s.expect(r, http.StatusForbidden, "forbidden", rc.method+" "+rc.path+" with the header")
		}
		// A token that is an administrator needs no header.
		s.expect(s.call(http.MethodGet, pathAdminQueues, s.adminToken(isoTenantA), nil), http.StatusOK, "", "administrator token")
	})

	t.Run("on when set", func(t *testing.T) {
		s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.DevAllowRoleHeader = true })
		producer := s.producerToken(isoTenantA)
		for _, rc := range adminRoutes {
			r := s.callWith(rc.method, rc.path, producer, map[string]any{}, header, admin)
			s.expect(r, http.StatusOK, "", rc.method+" "+rc.path+" with the header")
			r = s.call(rc.method, rc.path, producer, map[string]any{})
			s.expect(r, http.StatusForbidden, "forbidden", rc.method+" "+rc.path+" without the header")
		}
		// The shortcut names a role; it does not change the tenant.
		s.createTask(s.producerToken(isoTenantB), "iso-role")
		queues := s.callWith(http.MethodGet, pathAdminQueues, producer, nil, header, admin)
		s.expect(queues, http.StatusOK, "", "queue list through the shortcut")
		if queues.raw != `{}` {
			t.Fatalf("the shortcut showed queues of another tenant: %s", queues.raw)
		}
	})
}
