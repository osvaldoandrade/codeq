package server

import (
	"net/http"
	"strings"
	"testing"
	"time"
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
			s.expect(r, http.StatusBadRequest, "invalid 'before' (must not be in the future)", name+" as "+tenant)
		}
	}
	s.expect(s.call(http.MethodPost, pathCleanup, adminB, map[string]any{keyBefore: "soon"}), http.StatusBadRequest, "invalid 'before' (use RFC3339)", "malformed cutoff")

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
