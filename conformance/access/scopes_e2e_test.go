package access

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestNarrowScopesDoTheirJob: a service with one scope does all of its work
// with it, on real objects of its tenant.
func TestNarrowScopesDoTheirJob(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	const command = "narrow"
	producer := s.ProducerToken("tenant-a")
	worker := s.WorkerToken("tenant-a", "narrow-worker")
	only := func(scope string) string { return s.ScopedToken("tenant-a", []string{scope}, nil) }

	t.Run("codeq:schedules:manage", func(t *testing.T) {
		s.T = t
		token, path := only("codeq:schedules:manage"), "/v1/codeq/admin/schedules/nightly"
		spec := map[string]any{"cron": "0 0 29 2 *", "command": command, "payload": 1}
		run := func(token, label string) {
			t.Helper()
			r := s.Call(http.MethodPost, path+"/run", token, nil)
			s.Expect(r, http.StatusAccepted, "", label)
			// The tests below count the tasks of the tenant.
			id, _ := r.Body["id"].(string)
			s.Expect(s.Call(http.MethodDelete, suite.PathAdminTask(id), only("codeq:dlq:manage"), nil), http.StatusNoContent, "", "delete the task of "+label)
		}
		s.Expect(s.Call(http.MethodPut, path, token, spec), http.StatusCreated, "", "create")
		s.Expect(s.Call(http.MethodPut, path, token, spec), http.StatusOK, "", "repeat")
		s.Expect(s.Call(http.MethodGet, path, token, nil), http.StatusOK, "", "read")
		if list := s.Call(http.MethodGet, "/v1/codeq/admin/schedules", token, nil); list.Status != http.StatusOK || !strings.Contains(list.Raw, `"nightly"`) {
			t.Fatalf("list: %d %s", list.Status, list.Raw)
		}
		run(token, "a run")
		s.Expect(s.Call(http.MethodDelete, path, token, nil), http.StatusNoContent, "", "delete")
		s.Expect(s.Call(http.MethodGet, path, token, nil), http.StatusNotFound, domain.ErrNotFound.Code, "read deleted")
		// A schedule creates tasks, later on or by a run, and it may create no
		// reserved command that the token does not name.
		spec["command"] = "cf-logs"
		s.Expect(s.Call(http.MethodPut, path, token, spec), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "a reserved command")
		named := s.ScopedToken("tenant-a", []string{"codeq:schedules:manage"}, []string{"cf-logs"})
		s.Expect(s.Call(http.MethodPut, path, named, spec), http.StatusCreated, "", "a reserved command the token names")
		s.Expect(s.Call(http.MethodPost, path+"/run", token, nil), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "a run of a reserved command")
		run(named, "a run of a reserved command the token names")
	})

	t.Run("codeq:queues:read", func(t *testing.T) {
		s.T = t
		token := only("codeq:queues:read")
		id := s.CreateTask(producer, command)
		if queues := readyQueues(s, token, ""); !slices.Equal(queues, []string{command + " 1"}) {
			t.Fatalf("queues: %q", queues)
		}
		if ready := s.ReadyDepth(token, command); ready != 1 {
			t.Fatalf("counters: %v ready, want 1", ready)
		}
		if tasks := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command+"/tasks?state=ready", token, nil); tasks.Status != http.StatusOK || !strings.Contains(tasks.Raw, id) {
			t.Fatalf("tasks: %d %s", tasks.Status, tasks.Raw)
		}
	})

	t.Run("codeq:dlq:manage", func(t *testing.T) {
		s.T = t
		token := only("codeq:dlq:manage")
		const failing = "narrow-failing"
		r := s.Call(http.MethodPost, "/v1/codeq/tasks", producer, map[string]any{"command": failing, "payload": 1, "maxAttempts": 1})
		s.Expect(r, http.StatusAccepted, "", "create")
		id, _ := r.Body["id"].(string)
		deadLetter := func() {
			t.Helper()
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{failing}}), http.StatusOK, "", "claim")
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", worker, map[string]any{"delaySeconds": 0}), http.StatusOK, "", "nack")
		}
		deadLetter()
		s.Expect(s.Call(http.MethodPost, suite.PathAdminTask(id)+"/requeue", token, nil), http.StatusOK, "", "requeue")
		deadLetter()
		if bulk := s.Call(http.MethodPost, "/v1/codeq/admin/queues/"+failing+"/dlq/requeue", token, nil); bulk.Raw != `{"requeued":1,"remaining":false}` {
			t.Fatalf("requeue the queue: %d %s", bulk.Status, bulk.Raw)
		}
		s.Expect(s.Call(http.MethodDelete, suite.PathAdminTask(id), token, nil), http.StatusNoContent, "", "delete")
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/admin/tasks/cleanup", token, nil), http.StatusOK, "", "cleanup")
	})
}

// TestAllTenantsViewIsForOperators: with codeq:operator the queue list covers
// every tenant. Without it the parameter is refused, whatever else the token
// holds, and the answer names no other tenant.
func TestAllTenantsViewIsForOperators(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	const all = "/v1/codeq/admin/queues?allTenants=true"
	s.CreateTask(s.ProducerToken("tenant-a"), "view")
	s.CreateTask(s.ProducerToken("tenant-b"), "view")
	s.CreateTask(s.ProducerToken("tenant-b"), "view-b")
	// The operator belongs to a tenant of its own, which has no queues.
	operator := s.ScopedToken("platform", []string{"codeq:operator"}, nil)

	if got, want := readyQueues(s, operator, "&allTenants=true"), []string{"tenant-a view 1", "tenant-b view 1", "tenant-b view-b 1"}; !slices.Equal(got, want) {
		t.Fatalf("operator: %q, want %q", got, want)
	}
	for name, token := range map[string]string{
		"an administrator":                      s.AdminToken("tenant-a"),
		"the platform's administrator":          suite.StaticProducer,
		"a reader of queues":                    s.ScopedToken("tenant-a", []string{"codeq:queues:read"}, nil),
		"a token that spells the scope another": s.ScopedToken("tenant-a", []string{"codeq:operator:queues", "CODEQ:OPERATOR"}, nil),
	} {
		r := s.Call(http.MethodGet, all, token, nil)
		s.Expect(r, http.StatusForbidden, domain.ErrForbidden.Code, name)
		if strings.Contains(r.Raw, "tenant-b") || strings.Contains(r.Raw, "view") {
			t.Fatalf("%s learns about other tenants: %s", name, r.Raw)
		}
	}
	// The scope widens this one view and nothing else.
	both := s.ScopedToken("tenant-a", []string{"codeq:operator", "codeq:queues:read"}, nil)
	if own := readyQueues(s, both, ""); !slices.Equal(own, []string{"view 1"}) {
		t.Fatalf("an operator that reads its own queues: %q", own)
	}
	s.Node.Allow("allTenants") // the counters ignore it
	if stats := s.Call(http.MethodGet, "/v1/codeq/admin/queues/view-b?allTenants=true", both, nil); stats.Status != http.StatusOK || stats.Body["ready"] != float64(0) {
		t.Fatalf("the counters of another tenant's queue: %d %s", stats.Status, stats.Raw)
	}
	for _, value := range []string{"TRUE", "1", "", "yes"} {
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/queues?allTenants="+value, both, nil), http.StatusBadRequest, domain.ErrInvalidRequest.Code, "allTenants="+value)
	}
}

// TestOneTokenCreatesAndWorks: a token for the audience of the producers that
// carries worker scopes and a command grant creates a task and works on it, over
// HTTP and on the worker stream. It works with what it carries and nothing more,
// and a producer token without a worker scope, or with eventTypes that name
// nothing, does not work at all. TestTheScopesOfAWorkerTokenDecide has the token
// with worker scopes and no eventTypes, which works.
func TestOneTokenCreatesAndWorks(t *testing.T) {
	t.Parallel()
	const command = "both-ways"
	s := suite.New(t)
	workerScopes := strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result")
	key := s.ScopedToken("tenant-a", workerScopes, []string{command})

	id := s.CreateTask(key, command)
	claim := func(token string) suite.Answered {
		return s.Call(http.MethodPost, "/v1/codeq/tasks/claim", token, map[string]any{"commands": []string{command}})
	}
	// The grant is the token's own: the same key of another tenant sees nothing.
	if other := claim(s.ScopedToken("tenant-b", workerScopes, []string{command})); other.Status != http.StatusNoContent {
		t.Fatalf("the key of another tenant: %d %s", other.Status, other.Raw)
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", key, map[string]any{"commands": []string{"another"}}), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "a command outside the grant")
	s.Expect(claim(s.ScopedToken("tenant-a", []string{"codeq:result"}, []string{command})), http.StatusForbidden, domain.ErrForbidden.Code, "without the scope to claim")
	claimed := claim(key)
	s.Expect(claimed, http.StatusOK, "", "claim")
	if claimed.Body["id"] != id || claimed.Body["workerId"] != "api-key-of-tenant-a" {
		t.Fatalf("claimed %s, want task %s leased to the subject of the key", claimed.Raw, id)
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", key, map[string]any{"extendSeconds": 60}), http.StatusOK, "", "heartbeat")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/progress", key, map[string]any{"progress": 50}), http.StatusOK, "", "progress")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", key, map[string]any{"status": "COMPLETED", "result": suite.OkResult}), http.StatusOK, "", "result")
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", key, nil), http.StatusOK, "", "read the result")

	noScope := s.ScopedToken("tenant-a", nil, []string{command})
	noGrant := s.ScopedToken("tenant-a", workerScopes, []string{})
	for name, token := range map[string]string{
		"a producer": s.ProducerToken("tenant-a"), "an administrator": s.AdminToken("tenant-a"), "a grant alone": noScope, "worker scopes and an empty list": noGrant,
	} {
		s.Expect(claim(token), http.StatusForbidden, domain.ErrForbidden.Code, name)
	}

	// The same tokens on the worker stream.
	streamed := s.CreateTask(key, command)
	if task, err := streamClaim(s, key, command); err != nil || task.GetId() != streamed || task.GetTenantId() != "tenant-a" {
		t.Fatalf("claim on the stream: %v, %v; want task %s", task, err, streamed)
	}
	for name, token := range map[string]string{"a producer": s.ProducerToken("tenant-a"), "a grant alone": noScope, "worker scopes and an empty list": noGrant} {
		// The stream says what the token lacks, in the words of the worker routes.
		_, err := streamClaim(s, token, command)
		if end, says := status.Convert(err), claim(token).Body["message"]; end.Code() != codes.PermissionDenied || end.Message() != says {
			t.Errorf("%s on the stream: %v, want %s: %s", name, err, codes.PermissionDenied, says)
		}
	}
}

// streamClaim opens a worker stream with token, asks for one task of command
// and returns it, or the error the stream ended with.
func streamClaim(s *suite.Suite, token, command string) (*workerv1.Task, error) {
	s.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := workerv1.NewWorkerStreamClient(s.WorkerStreams()).Stream(ctx)
	if err != nil {
		return nil, err
	}
	// A send on a stream that the server has ended fails with io.EOF; the
	// reason comes from Recv.
	_ = stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}})
	if _, err := stream.Recv(); err != nil {
		return nil, err
	}
	_ = stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, LeaseSeconds: 60}}})
	event, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if event.GetTask() == nil {
		s.T.Fatalf("the stream answered a Ready with %v", event)
	}
	return event.GetTask().GetTask(), nil
}
