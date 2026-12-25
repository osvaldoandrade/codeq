package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file use narrow tokens for the work they are meant for.
// tenant_conformance_scopes_e2e_test.go shows what each of them cannot do.

// TestNarrowScopesDoTheirJob: a service with one scope does all of its work
// with it, on real objects of its tenant.
func TestNarrowScopesDoTheirJob(t *testing.T) {
	s := newBindingSuite(t)
	const command = "narrow"
	producer := s.producerToken(isoTenantA)
	worker := s.workerToken(isoTenantA, "narrow-worker")
	only := func(scope string) string { return s.scopedToken(isoTenantA, []string{scope}, nil) }

	t.Run(auth.ScopeSchedulesManage, func(t *testing.T) {
		s.t = t
		token, path := only(auth.ScopeSchedulesManage), pathAdmin+"/schedules/nightly"
		spec := map[string]any{keyCron: "0 0 29 2 *", keyCommand: command, keyPayload: 1}
		s.expect(s.call(http.MethodPut, path, token, spec), http.StatusCreated, "", "create")
		s.expect(s.call(http.MethodPut, path, token, spec), http.StatusOK, "", "repeat")
		s.expect(s.call(http.MethodGet, path, token, nil), http.StatusOK, "", "read")
		if list := s.call(http.MethodGet, pathAdmin+"/schedules", token, nil); list.status != http.StatusOK || !strings.Contains(list.raw, `"nightly"`) {
			t.Fatalf("list: %d %s", list.status, list.raw)
		}
		s.expect(s.call(http.MethodDelete, path, token, nil), http.StatusNoContent, "", "delete")
		s.expect(s.call(http.MethodGet, path, token, nil), http.StatusNotFound, domain.ErrNotFound.Code, "read deleted")
		// A schedule creates tasks later on, and it may create no reserved
		// command that the token does not name.
		spec[keyCommand] = "cf-logs"
		s.expect(s.call(http.MethodPut, path, token, spec), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "a reserved command")
	})

	t.Run(auth.ScopeQueuesRead, func(t *testing.T) {
		s.t = t
		token := only(auth.ScopeQueuesRead)
		id := s.createTask(producer, command)
		if list := s.call(http.MethodGet, pathAdminQueues, token, nil); list.status != http.StatusOK || list.raw != `{"codeq:q:narrow:tenant-a:pending:0":1}` {
			t.Fatalf("queues: %d %s", list.status, list.raw)
		}
		if ready := s.readyDepth(token, command); ready != 1 {
			t.Fatalf("counters: %v ready, want 1", ready)
		}
		if tasks := s.call(http.MethodGet, pathAdminQueues+"/"+command+"/tasks?state=ready", token, nil); tasks.status != http.StatusOK || !strings.Contains(tasks.raw, id) {
			t.Fatalf("tasks: %d %s", tasks.status, tasks.raw)
		}
	})

	t.Run(auth.ScopeDLQManage, func(t *testing.T) {
		s.t = t
		token := only(auth.ScopeDLQManage)
		const failing = "narrow-failing"
		r := s.call(http.MethodPost, pathTasks, producer, map[string]any{keyCommand: failing, keyPayload: 1, "maxAttempts": 1})
		s.expect(r, http.StatusAccepted, "", "create")
		id, _ := r.body[keyID].(string)
		deadLetter := func() {
			t.Helper()
			s.expect(s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{failing}}), http.StatusOK, "", "claim")
			s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/nack", worker, map[string]any{fwdDelay: 0}), http.StatusOK, "", "nack")
		}
		deadLetter()
		s.expect(s.call(http.MethodPost, pathAdminTask(id)+"/requeue", token, nil), http.StatusOK, "", "requeue")
		deadLetter()
		if bulk := s.call(http.MethodPost, pathAdminQueues+"/"+failing+"/dlq/requeue", token, nil); bulk.raw != `{"requeued":1,"remaining":false}` {
			t.Fatalf("requeue the queue: %d %s", bulk.status, bulk.raw)
		}
		s.expect(s.call(http.MethodDelete, pathAdminTask(id), token, nil), http.StatusNoContent, "", "delete")
		s.expect(s.call(http.MethodPost, pathCleanup, token, nil), http.StatusOK, "", "cleanup")
	})
}

// TestAllTenantsViewIsForOperators: with codeq:operator the queue list covers
// every tenant. Without it the parameter is refused, whatever else the token
// holds, and the answer names no other tenant.
func TestAllTenantsViewIsForOperators(t *testing.T) {
	s := newBindingSuite(t)
	const all = pathAdminQueues + "?allTenants=true"
	s.createTask(s.producerToken(isoTenantA), "view")
	s.createTask(s.producerToken(isoTenantB), "view")
	s.createTask(s.producerToken(isoTenantB), "view-b")
	// The operator belongs to a tenant of its own, which has no queues.
	operator := s.scopedToken("platform", []string{auth.ScopeOperator}, nil)

	got := s.call(http.MethodGet, all, operator, nil)
	if want := `{"codeq:q:view-b:tenant-b:pending:0":1,"codeq:q:view:tenant-a:pending:0":1,"codeq:q:view:tenant-b:pending:0":1}`; got.status != http.StatusOK || got.raw != want {
		t.Fatalf("operator: %d %s, want %s", got.status, got.raw, want)
	}
	for name, token := range map[string]string{
		"an administrator":                      s.adminToken(isoTenantA),
		"the platform's administrator":          staticProducerTok,
		"a reader of queues":                    s.scopedToken(isoTenantA, []string{auth.ScopeQueuesRead}, nil),
		"a token that spells the scope another": s.scopedToken(isoTenantA, []string{"codeq:operator:queues", "CODEQ:OPERATOR"}, nil),
	} {
		r := s.call(http.MethodGet, all, token, nil)
		s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, name)
		if strings.Contains(r.raw, isoTenantB) || strings.Contains(r.raw, "view") {
			t.Fatalf("%s learns about other tenants: %s", name, r.raw)
		}
	}
	// The scope widens this one view and nothing else.
	both := s.scopedToken(isoTenantA, []string{auth.ScopeOperator, auth.ScopeQueuesRead}, nil)
	if own := s.call(http.MethodGet, pathAdminQueues, both, nil); own.raw != `{"codeq:q:view:tenant-a:pending:0":1}` {
		t.Fatalf("an operator that reads its own queues: %d %s", own.status, own.raw)
	}
	if stats := s.call(http.MethodGet, pathAdminQueues+"/view-b?allTenants=true", both, nil); stats.status != http.StatusOK || stats.body["ready"] != float64(0) {
		t.Fatalf("the counters of another tenant's queue: %d %s", stats.status, stats.raw)
	}
	for _, value := range []string{"TRUE", "1", "", "yes"} {
		s.expect(s.call(http.MethodGet, pathAdminQueues+"?allTenants="+value, both, nil), http.StatusBadRequest, domain.ErrInvalidRequest.Code, "allTenants="+value)
	}
}

// TestOneTokenCreatesAndWorks: a token for the audience of the producers that
// carries worker scopes and a command grant creates a task and works on it,
// with allowProducerAsWorker off, over HTTP and on the worker stream. It works
// with what it carries and nothing more, and a producer token without the two
// does not work at all.
func TestOneTokenCreatesAndWorks(t *testing.T) {
	const command = "both-ways"
	s := newBindingSuite(t)
	if s.app.Config.AllowProducerAsWorker {
		t.Fatal("the suite runs with allowProducerAsWorker on")
	}
	workerScopes := strings.Fields(isoWorkerScopes)
	key := s.scopedToken(isoTenantA, workerScopes, []string{command})

	id := s.createTask(key, command)
	claim := func(token string) apiResult {
		return s.call(http.MethodPost, pathClaim, token, map[string]any{keyCommands: []string{command}})
	}
	// The grant is the token's own: the same key of another tenant sees nothing.
	if other := claim(s.scopedToken(isoTenantB, workerScopes, []string{command})); other.status != http.StatusNoContent {
		t.Fatalf("the key of another tenant: %d %s", other.status, other.raw)
	}
	s.expect(s.call(http.MethodPost, pathClaim, key, map[string]any{keyCommands: []string{"another"}}), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "a command outside the grant")
	s.expect(claim(s.scopedToken(isoTenantA, []string{auth.ScopeResult}, []string{command})), http.StatusForbidden, domain.ErrForbidden.Code, "without the scope to claim")
	claimed := claim(key)
	s.expect(claimed, http.StatusOK, "", "claim")
	if claimed.body[keyID] != id || claimed.body["workerId"] != "api-key-of-"+isoTenantA {
		t.Fatalf("claimed %s, want task %s leased to the subject of the key", claimed.raw, id)
	}
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", key, map[string]any{"extendSeconds": 60}), http.StatusOK, "", "heartbeat")
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/progress", key, map[string]any{"progress": 50}), http.StatusOK, "", "progress")
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/result", key, map[string]any{keyStatus: statusCompleted, keyResult: okResult}), http.StatusOK, "", "result")
	s.expect(s.call(http.MethodGet, pathTasks+"/"+id+"/result", key, nil), http.StatusOK, "", "read the result")

	noScope := s.scopedToken(isoTenantA, nil, []string{command})
	noGrant := s.scopedToken(isoTenantA, workerScopes, nil)
	for name, token := range map[string]string{
		"a producer": s.producerToken(isoTenantA), "an administrator": s.adminToken(isoTenantA), "a grant alone": noScope, "worker scopes alone": noGrant,
	} {
		s.expect(claim(token), http.StatusUnauthorized, domain.ErrUnauthorized.Code, name)
	}

	// The same tokens on the worker stream.
	streamed := s.createTask(key, command)
	if task, err := s.streamClaim(key, command); err != nil || task.GetId() != streamed || task.GetTenantId() != isoTenantA {
		t.Fatalf("claim on the stream: %v, %v; want task %s", task, err, streamed)
	}
	for name, token := range map[string]string{"a producer": s.producerToken(isoTenantA), "a grant alone": noScope, "worker scopes alone": noGrant} {
		if _, err := s.streamClaim(token, command); status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s on the stream: %v, want %s", name, err, codes.Unauthenticated)
		}
	}
}

// streamClaim opens a worker stream with token, asks for one task of command
// and returns it, or the error the stream ended with.
func (s *bindingSuite) streamClaim(token, command string) (*workerpb.Task, error) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := workerpb.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		return nil, err
	}
	// A send on a stream that the server has ended fails with io.EOF; the
	// reason comes from Recv.
	_ = stream.Send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: token}}})
	if _, err := stream.Recv(); err != nil {
		return nil, err
	}
	_ = stream.Send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Ready{Ready: &workerpb.Ready{Commands: []string{command}, LeaseSeconds: 60}}})
	event, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if event.GetTask() == nil {
		s.t.Fatalf("the stream answered a Ready with %v", event)
	}
	return event.GetTask().GetTask(), nil
}

// TestAllowProducerAsWorkerStillWorks: the deprecated setting does what it
// did, on both transports, and takes nothing from a token that has worker
// scopes and a grant of its own.
func TestAllowProducerAsWorkerStillWorks(t *testing.T) {
	const command, reserved = "promoted", "cf-logs"
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.AllowProducerAsWorker = true })
	producer := s.producerToken(isoTenantA)
	key := s.scopedToken(isoTenantA, []string{auth.ScopeClaim}, []string{reserved})
	claim := func(token, command string) apiResult {
		return s.call(http.MethodPost, pathClaim, token, map[string]any{keyCommands: []string{command}})
	}

	id := s.createTask(producer, command)
	s.expect(claim(producer, command), http.StatusOK, "", "a producer claims")
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/result", producer, map[string]any{keyStatus: statusCompleted, keyResult: okResult}), http.StatusOK, "", "and reports a result")
	s.expect(claim(producer, reserved), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "a producer claims a reserved command")
	id = s.createTask(producer, command)
	if task, err := s.streamClaim(producer, command); err != nil || task.GetId() != id {
		t.Fatalf("a producer claims on the stream: %v, %v; want task %s", task, err, id)
	}

	own := s.createTask(key, reserved)
	if r := claim(key, reserved); r.status != http.StatusOK || r.body[keyID] != own {
		t.Fatalf("a worker claims the command it names: %d %s, want task %s", r.status, r.raw, own)
	}
	id = s.createTask(producer, command)
	if r := claim(key, command); r.status != http.StatusOK || r.body[keyID] != id {
		t.Fatalf("and any other through the setting: %d %s, want task %s", r.status, r.raw, id)
	}
}
