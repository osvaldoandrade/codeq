package server

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A lease belongs to a worker inside a tenant (ADR 0018 rule 2), so a worker
// has a name. Over HTTP it is the subject of the token. On the worker stream
// Hello may give another one.

// namelessTokens are worker tokens of tenant A that name no subject, one for
// each way a token gets to the worker routes.
func (s *bindingSuite) namelessTokens() map[string]string {
	scopes, everyCommand := strings.Fields(isoWorkerScopes), []string{"*"}
	without := func(claims map[string]any) { delete(claims, claimSubject) }
	forWorkers := func(claims map[string]any) { claims[claimAudience] = topicTestWorkerAudience }
	return map[string]string{
		"a worker's audience":            s.scopedToken(isoTenantA, scopes, everyCommand, forWorkers, without),
		"a producer's audience":          s.scopedToken(isoTenantA, scopes, everyCommand, without),
		"a worker's audience and blanks": s.scopedToken(isoTenantA, scopes, everyCommand, forWorkers, func(claims map[string]any) { claims[claimSubject] = "  " }),
	}
}

// hold creates a task of tenant A, leases it to worker and returns its ID.
func (s *bindingSuite) hold(worker string) string {
	s.t.Helper()
	const command = "named"
	id := s.createTask(s.producerToken(isoTenantA), command)
	claimed := s.call(http.MethodPost, pathClaim, s.workerToken(isoTenantA, worker), map[string]any{keyCommands: []string{command}, "leaseSeconds": 600})
	s.expect(claimed, http.StatusOK, "", "claim as "+worker)
	if claimed.body[keyID] != id || claimed.body["workerId"] != worker {
		s.t.Fatalf("claimed %s, want task %s leased to %s", claimed.raw, id, worker)
	}
	return id
}

// workerRoutes returns every worker route there is, by the table of scopes.
func workerRoutes(t *testing.T) []string {
	t.Helper()
	routes := slices.DeleteFunc(slices.Sorted(maps.Keys(routeScopes)), func(row string) bool {
		return len(routeScopes[row]) == 0 || strings.Contains(row, adminPrefix)
	})
	if len(routes) < 9 {
		t.Fatalf("the table has the worker routes %q, want at least 9", routes)
	}
	return routes
}

func TestWorkerRoutesAskForASubject(t *testing.T) {
	const holder = "worker-with-a-name"
	s := newBindingSuite(t)
	id := s.hold(holder)
	read := func() string {
		return s.call(http.MethodGet, pathTasks+"/"+id, s.adminToken(isoTenantA), nil).raw
	}
	before := read()
	for from, token := range s.namelessTokens() {
		refused := func(r apiResult, route string) {
			t.Helper()
			s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, from+", "+route)
			if r.body["message"] != "a worker token must name its subject" {
				t.Errorf("%s, %s: %s", from, route, r.raw)
			}
		}
		for _, row := range workerRoutes(t) {
			refused(s.request(row, token), row)
		}
		// The operations of a lease holder, on a task that is held.
		for op, call := range leaseRouteCalls(id) {
			refused(s.call(http.MethodPost, call.path, token, call.body), op)
		}
	}
	if after := read(); after != before {
		t.Fatalf("the task changed:\n before %s\n after  %s", before, after)
	}
	calls, named := leaseRouteCalls(id), s.workerToken(isoTenantA, holder)
	for _, op := range []string{"heartbeat", "progress", "result"} {
		s.expect(s.call(http.MethodPost, calls[op].path, named, calls[op].body), http.StatusOK, "", "the holder, "+op)
	}
}

// streamAs opens a worker stream with token for the worker that Hello names,
// and returns it with the name the session got.
func (s *bindingSuite) streamAs(ctx context.Context, token, workerID string) (workerv1.WorkerStream_StreamClient, string, error) {
	s.t.Helper()
	stream, err := workerv1.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		return nil, "", err
	}
	// The reason a session is refused for comes from Recv.
	_ = stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token, WorkerId: workerID}}})
	ack, err := stream.Recv()
	return stream, ack.GetHelloAck().GetWorkerId(), err
}

// leaseEvents are the messages of a lease holder about the task id, each with
// how its answer is read: the code, "" when it was accepted.
func leaseEvents(id string) map[string]struct {
	event  *workerv1.WorkerEvent
	answer func(*workerv1.ServerEvent) (code string, answered bool)
} {
	result := &workerv1.Result{TaskId: id, Status: statusCompleted, ResultJson: []byte(`{"ok":true}`)}
	return map[string]struct {
		event  *workerv1.WorkerEvent
		answer func(*workerv1.ServerEvent) (string, bool)
	}{
		"heartbeat": {
			&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: id, ExtendSeconds: 60}}},
			func(e *workerv1.ServerEvent) (string, bool) {
				return e.GetHeartbeatAck().GetRefusal().GetCode(), e.GetHeartbeatAck() != nil
			},
		},
		"abandon": {
			&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Abandon{Abandon: &workerv1.Abandon{TaskId: id}}},
			func(e *workerv1.ServerEvent) (string, bool) {
				return e.GetAbandonAck().GetRefusal().GetCode(), e.GetAbandonAck() != nil
			},
		},
		"nack": {
			&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Nack{Nack: &workerv1.Nack{TaskId: id}}},
			func(e *workerv1.ServerEvent) (string, bool) {
				return e.GetNackAck().GetRefusal().GetCode(), e.GetNackAck() != nil
			},
		},
		"defer": {
			&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Defer{Defer: &workerv1.Defer{TaskId: id}}},
			func(e *workerv1.ServerEvent) (string, bool) {
				return e.GetDeferAck().GetRefusal().GetCode(), e.GetDeferAck() != nil
			},
		},
		"result": {
			&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: result}},
			func(e *workerv1.ServerEvent) (string, bool) {
				return e.GetResultAck().GetRefusal().GetCode(), e.GetResultAck() != nil
			},
		},
		"batch results": {
			&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: &workerv1.ResultBatch{Results: []*workerv1.Result{result}}}},
			func(e *workerv1.ServerEvent) (string, bool) {
				acks := e.GetResultAckBatch().GetAcks()
				if len(acks) != 1 {
					return "", false
				}
				return acks[0].GetRefusal().GetCode(), true
			},
		},
	}
}

func TestWorkerStreamAsksForAWorker(t *testing.T) {
	const holder = "worker-with-a-name"
	s := newBindingSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id := s.hold(holder)
	for from, token := range s.namelessTokens() {
		// A name of blanks is one that no worker may have.
		for workerID, want := range map[string]codes.Code{"": codes.PermissionDenied, "  ": codes.InvalidArgument} {
			if _, _, err := s.streamAs(ctx, token, workerID); status.Code(err) != want {
				t.Errorf("%s, Hello with worker_id %q: %v, want %s", from, workerID, err, want)
			}
		}
		// Hello names the worker, and every operation is that worker's.
		stream, as, err := s.streamAs(ctx, token, "another-worker")
		if err != nil || as != "another-worker" {
			t.Fatalf("%s, Hello that names a worker: %q, %v", from, as, err)
		}
		for op, message := range leaseEvents(id) {
			if err := stream.Send(message.event); err != nil {
				t.Fatalf("%s, %s: %v", from, op, err)
			}
			event, err := stream.Recv()
			if err != nil {
				t.Fatalf("%s, %s: %v", from, op, err)
			}
			if code, answered := message.answer(event); !answered || code != domain.ErrNotLeaseOwner.Code {
				t.Errorf("%s, %s by a worker that does not hold the task: %v, want %s", from, op, event, domain.ErrNotLeaseOwner.Code)
			}
		}
		_ = stream.CloseSend()
	}

	// The subject names the worker when Hello does not.
	stream, as, err := s.streamAs(ctx, s.scopedToken(isoTenantA, []string{auth.ScopeResult}, []string{"*"}, func(claims map[string]any) { claims[claimSubject] = holder }), "")
	if err != nil || as != holder {
		t.Fatalf("a token that names its subject: %q, %v", as, err)
	}
	message := leaseEvents(id)["result"]
	if err := stream.Send(message.event); err != nil {
		t.Fatal(err)
	}
	event, err := stream.Recv()
	if code, answered := message.answer(event); err != nil || !answered || code != "" {
		t.Fatalf("the holder's result: %v, %v", event, err)
	}
}
