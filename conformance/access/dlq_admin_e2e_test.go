package access

import (
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

const (
	dlqE2ECommand = "dlq-e2e"
	pathBulkDLQ   = "/v1/codeq/admin/queues/" + dlqE2ECommand + "/dlq/requeue"
	codeNotInDLQ  = "task_not_in_dlq"
)

// TestDLQAdminE2E drives the dead-letter administration routes through the
// production router: an admin requeues, bulk-requeues and deletes; every
// other token kind is refused, and another tenant's admin sees nothing.
func TestDLQAdminE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	t.Run("lifecycle", func(t *testing.T) { s.T = t; dlqLifecycle(s) })
	t.Run("access", func(t *testing.T) { s.T = t; dlqAccess(s) })
}

// deadLetterE2E creates a one-attempt task as the static producer, claims
// it as the static worker and nacks it into the dead-letter queue.
func deadLetterE2E(s *suite.Suite) string {
	s.T.Helper()
	r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{"command": dlqE2ECommand, "payload": map[string]any{"k": "v"}, "maxAttempts": 1})
	s.Expect(r, http.StatusAccepted, "", "create")
	id, _ := r.Body["id"].(string)
	claimE2E(s, id)
	r = s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"delaySeconds": 0, "reason": "boom"})
	s.Expect(r, http.StatusOK, "", "nack")
	if r.Body["status"] != "dlq" {
		s.T.Fatalf("nack did not dead-letter: %s", r.Raw)
	}
	return id
}

func claimE2E(s *suite.Suite, id string) {
	s.T.Helper()
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{dlqE2ECommand}})
	s.Expect(r, http.StatusOK, "", "claim")
	if r.Body["id"] != id {
		s.T.Fatalf("claimed %v, want %s", r.Body["id"], id)
	}
}

func dlqLifecycle(s *suite.Suite) {
	id := deadLetterE2E(s)
	s.ExpectTaskStatus(id, "FAILED")

	r := s.Call(http.MethodPost, suite.PathAdminTask(id)+"/requeue", suite.StaticProducer, nil)
	s.Expect(r, http.StatusOK, "", "requeue")
	if r.Body["status"] != "PENDING" || r.Body["attempts"] != nil || r.Body["error"] != nil {
		s.T.Fatalf("requeued task %s", r.Raw)
	}
	s.Expect(s.Call(http.MethodPost, suite.PathAdminTask(id)+"/requeue", suite.StaticProducer, nil), http.StatusConflict, codeNotInDLQ, "requeue twice")

	claimE2E(s, id)
	s.Expect(s.Call(http.MethodDelete, suite.PathAdminTask(id), suite.StaticProducer, nil), http.StatusConflict, "task_in_progress", "delete in progress")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"delaySeconds": 0}), http.StatusOK, "", "nack again")

	s.Expect(s.Call(http.MethodPost, pathBulkDLQ+"?limit=ten", suite.StaticProducer, nil), http.StatusBadRequest, "", "bulk bad limit")
	s.Expect(s.Call(http.MethodPost, pathBulkDLQ+"?limit=5000", suite.StaticProducer, nil), http.StatusBadRequest, "", "bulk limit too high")
	r = s.Call(http.MethodPost, pathBulkDLQ, suite.StaticProducer, nil)
	s.Expect(r, http.StatusOK, "", "bulk requeue")
	if r.Raw != `{"requeued":1,"remaining":false}` {
		s.T.Fatalf("bulk requeue answered %s", r.Raw)
	}
	s.ExpectTaskStatus(id, "PENDING")

	claimE2E(s, id)
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"delaySeconds": 0}), http.StatusOK, "", "nack to delete")
	r = s.Call(http.MethodDelete, suite.PathAdminTask(id), suite.StaticProducer, nil)
	if r.Status != http.StatusNoContent || r.Raw != "" {
		s.T.Fatalf("delete: %d %q, want 204 with no body", r.Status, r.Raw)
	}
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, suite.StaticProducer, nil), http.StatusNotFound, "", "read deleted")
	s.Expect(s.Call(http.MethodDelete, suite.PathAdminTask(id), suite.StaticProducer, nil), http.StatusNotFound, "task_not_found", "delete twice")
	s.Expect(s.Call(http.MethodPost, suite.PathAdminTask(id)+"/requeue", suite.StaticProducer, nil), http.StatusNotFound, "task_not_found", "requeue deleted")
}

func dlqAccess(s *suite.Suite) {
	id := deadLetterE2E(s)
	otherAdmin := s.AdminToken("acme")
	s.Expect(s.Call(http.MethodPost, suite.PathAdminTask(id)+"/requeue", otherAdmin, nil), http.StatusNotFound, "task_not_found", "other tenant requeue")
	s.Expect(s.Call(http.MethodDelete, suite.PathAdminTask(id), otherAdmin, nil), http.StatusNotFound, "task_not_found", "other tenant delete")
	r := s.Call(http.MethodPost, pathBulkDLQ, otherAdmin, nil)
	s.Expect(r, http.StatusOK, "", "other tenant bulk")
	if r.Raw != `{"requeued":0,"remaining":false}` {
		s.T.Fatalf("other tenant bulk requeue answered %s", r.Raw)
	}

	publish := s.BindingToken("Publish", "acme", "orders", "pod-1", nil)
	subscribe := s.BindingToken("Subscribe", "acme", "orders", "pod-1", nil)
	for _, rc := range []struct{ method, path string }{
		{http.MethodPost, suite.PathAdminTask(id) + "/requeue"},
		{http.MethodDelete, suite.PathAdminTask(id)},
		{http.MethodPost, pathBulkDLQ},
	} {
		s.Expect(s.Call(rc.method, rc.path, suite.StaticWorker, nil), http.StatusUnauthorized, "", "worker "+rc.path)
		s.Expect(s.Call(rc.method, rc.path, publish, nil), http.StatusForbidden, "route_not_allowed", "binding publish "+rc.path)
		s.Expect(s.Call(rc.method, rc.path, subscribe, nil), http.StatusUnauthorized, "", "binding subscribe "+rc.path)
	}
	s.ExpectTaskStatus(id, "FAILED")
}

// TestLeaderForward_DLQAdminThroughFollower sends every dead-letter admin
// write to Raft followers: each is forwarded to the leader and replicated,
// never answered with a redirect.
func TestLeaderForward_DLQAdminThroughFollower(t *testing.T) {
	t.Parallel()
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(10 * time.Second)
	f := c.Others(leader)

	deadLetter := func() string {
		r := c.Call(f[0], http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1, "maxAttempts": 1}, nil)
		c.Expect(r, http.StatusAccepted, "", "create via follower")
		id, _ := r.Body["id"].(string)
		r = c.Claim(f[1], "dev-token", 0)
		c.Expect(r, http.StatusOK, "", "claim via follower")
		if r.Body["id"] != id {
			t.Fatalf("claimed %v, want %s", r.Body["id"], id)
		}
		r = c.Call(f[0], http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", "dev-token", map[string]any{"delaySeconds": 0}, nil)
		c.Expect(r, http.StatusOK, "", "nack via follower")
		return id
	}
	leaderStatus := func(id string) string {
		r := c.Call(leader, http.MethodGet, "/v1/codeq/tasks/"+id, "dev-token", nil, nil)
		status, _ := r.Body["status"].(string)
		return status
	}

	id := deadLetter()
	c.Expect(c.Call(f[1], http.MethodPost, suite.PathAdminTask(id)+"/requeue", "dev-token", nil, nil), http.StatusOK, "", "requeue via follower")
	if got := leaderStatus(id); got != "PENDING" {
		t.Fatalf("leader sees %q after a forwarded requeue", got)
	}
	r := c.Claim(f[0], "dev-token", 0)
	c.Expect(r, http.StatusOK, "", "claim the requeued task")
	c.Expect(c.Call(f[1], http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", "dev-token", map[string]any{"delaySeconds": 0}, nil), http.StatusOK, "", "dead-letter again")

	r = c.Call(f[0], http.MethodPost, "/v1/codeq/admin/queues/GENERATE_MASTER/dlq/requeue", "dev-token", nil, nil)
	c.Expect(r, http.StatusOK, "", "bulk requeue via follower")
	if r.Raw != `{"requeued":1,"remaining":false}` {
		t.Fatalf("bulk requeue via follower answered %s", r.Raw)
	}
	c.Expect(c.Call(f[1], http.MethodDelete, suite.PathAdminTask(id), "dev-token", nil, nil), http.StatusNoContent, "", "delete via follower")
	c.Expect(c.Call(leader, http.MethodGet, "/v1/codeq/tasks/"+id, "dev-token", nil, nil), http.StatusNotFound, "", "leader after delete")
}
