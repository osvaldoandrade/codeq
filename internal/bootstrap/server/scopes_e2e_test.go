package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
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
		run := func(token, label string) {
			t.Helper()
			r := s.call(http.MethodPost, path+"/run", token, nil)
			s.expect(r, http.StatusAccepted, "", label)
			// The tests below count the tasks of the tenant.
			id, _ := r.body[keyID].(string)
			s.expect(s.call(http.MethodDelete, pathAdminTask(id), only(auth.ScopeDLQManage), nil), http.StatusNoContent, "", "delete the task of "+label)
		}
		s.expect(s.call(http.MethodPut, path, token, spec), http.StatusCreated, "", "create")
		s.expect(s.call(http.MethodPut, path, token, spec), http.StatusOK, "", "repeat")
		s.expect(s.call(http.MethodGet, path, token, nil), http.StatusOK, "", "read")
		if list := s.call(http.MethodGet, pathAdmin+"/schedules", token, nil); list.status != http.StatusOK || !strings.Contains(list.raw, `"nightly"`) {
			t.Fatalf("list: %d %s", list.status, list.raw)
		}
		run(token, "a run")
		s.expect(s.call(http.MethodDelete, path, token, nil), http.StatusNoContent, "", "delete")
		s.expect(s.call(http.MethodGet, path, token, nil), http.StatusNotFound, domain.ErrNotFound.Code, "read deleted")
		// A schedule creates tasks, later on or by a run, and it may create no
		// reserved command that the token does not name.
		spec[keyCommand] = "cf-logs"
		s.expect(s.call(http.MethodPut, path, token, spec), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "a reserved command")
		named := s.scopedToken(isoTenantA, []string{auth.ScopeSchedulesManage}, []string{"cf-logs"})
		s.expect(s.call(http.MethodPut, path, named, spec), http.StatusCreated, "", "a reserved command the token names")
		s.expect(s.call(http.MethodPost, path+"/run", token, nil), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "a run of a reserved command")
		run(named, "a run of a reserved command the token names")
	})

	t.Run(auth.ScopeQueuesRead, func(t *testing.T) {
		s.t = t
		token := only(auth.ScopeQueuesRead)
		id := s.createTask(producer, command)
		if queues := s.readyQueues(token, ""); !slices.Equal(queues, []string{command + " 1"}) {
			t.Fatalf("queues: %q", queues)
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

	if got, want := s.readyQueues(operator, everyTenant), []string{"tenant-a view 1", "tenant-b view 1", "tenant-b view-b 1"}; !slices.Equal(got, want) {
		t.Fatalf("operator: %q, want %q", got, want)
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
	if own := s.readyQueues(both, ""); !slices.Equal(own, []string{"view 1"}) {
		t.Fatalf("an operator that reads its own queues: %q", own)
	}
	s.checked.Allow("allTenants") // the counters ignore it
	if stats := s.call(http.MethodGet, pathAdminQueues+"/view-b?allTenants=true", both, nil); stats.status != http.StatusOK || stats.body["ready"] != float64(0) {
		t.Fatalf("the counters of another tenant's queue: %d %s", stats.status, stats.raw)
	}
	for _, value := range []string{"TRUE", "1", "", "yes"} {
		s.expect(s.call(http.MethodGet, pathAdminQueues+"?allTenants="+value, both, nil), http.StatusBadRequest, domain.ErrInvalidRequest.Code, "allTenants="+value)
	}
}

// TestOneTokenCreatesAndWorks: a token for the audience of the producers that
// carries worker scopes and a command grant creates a task and works on it, over
// HTTP and on the worker stream. It works with what it carries and nothing more,
// and a producer token without the two does not work at all.
func TestOneTokenCreatesAndWorks(t *testing.T) {
	const command = "both-ways"
	s := newBindingSuite(t)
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
		s.expect(claim(token), http.StatusForbidden, domain.ErrForbidden.Code, name)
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
		// The stream of v1 says what the token lacks, in the words of the worker routes.
		if end, says := s.refusedV1(token), claim(token).body["message"]; end.Code() != codes.PermissionDenied || end.Message() != says {
			t.Errorf("%s on the stream of v1: %v, want %s: %s", name, end, codes.PermissionDenied, says)
		}
	}
}

// refusedV1 opens a worker stream of v1 with a token that it refuses, and returns how it
// ended.
func (s *bindingSuite) refusedV1(token string) *status.Status {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := workerv1.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	_ = stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}})
	event, err := stream.Recv()
	if err == nil {
		s.t.Fatalf("the stream took the token and answered %v", event)
	}
	return status.Convert(err)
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
