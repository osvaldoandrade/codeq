package access

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// namelessTokens are worker tokens of tenant A that name no subject, one for
// each way a token gets to the worker routes.
func namelessTokens(s *suite.Suite) map[string]string {
	scopes, everyCommand := strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"), []string{"*"}
	without := func(claims map[string]any) { delete(claims, "sub") }
	forWorkers := func(claims map[string]any) { claims["aud"] = "codeq-worker" }
	return map[string]string{
		"a worker's audience":            s.ScopedToken("tenant-a", scopes, everyCommand, forWorkers, without),
		"a producer's audience":          s.ScopedToken("tenant-a", scopes, everyCommand, without),
		"a worker's audience and blanks": s.ScopedToken("tenant-a", scopes, everyCommand, forWorkers, func(claims map[string]any) { claims["sub"] = "  " }),
	}
}

// hold creates a task of tenant A, leases it to worker and returns its ID.
func hold(s *suite.Suite, worker string) string {
	s.T.Helper()
	const command = "named"
	id := s.CreateTask(s.ProducerToken("tenant-a"), command)
	claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", s.WorkerToken("tenant-a", worker), map[string]any{"commands": []string{command}, "leaseSeconds": 600})
	s.Expect(claimed, http.StatusOK, "", "claim as "+worker)
	if claimed.Body["id"] != id || claimed.Body["workerId"] != worker {
		s.T.Fatalf("claimed %s, want task %s leased to %s", claimed.Raw, id, worker)
	}
	return id
}

func TestWorkerRoutesAskForASubject(t *testing.T) {
	t.Parallel()
	const holder = "worker-with-a-name"
	s := suite.New(t)
	id := hold(s, holder)
	read := func() string {
		return s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, s.AdminToken("tenant-a"), nil).Raw
	}
	before := read()
	for from, token := range namelessTokens(s) {
		refused := func(r suite.ApiResult, route string) {
			t.Helper()
			s.Expect(r, http.StatusForbidden, domain.ErrForbidden.Code, from+", "+route)
			if r.Body["message"] != "a worker token must name its subject" {
				t.Errorf("%s, %s: %s", from, route, r.Raw)
			}
		}
		for _, row := range suite.WorkerRoutes(t) {
			refused(s.Request(row, token), row)
		}
		// The operations of a lease holder, on a task that is held.
		for op, call := range leaseRouteCalls(id) {
			refused(s.Call(http.MethodPost, call.path, token, call.body), op)
		}
	}
	if after := read(); after != before {
		t.Fatalf("the task changed:\n before %s\n after  %s", before, after)
	}
	calls, named := leaseRouteCalls(id), s.WorkerToken("tenant-a", holder)
	for _, op := range []string{"heartbeat", "progress", "result"} {
		s.Expect(s.Call(http.MethodPost, calls[op].path, named, calls[op].body), http.StatusOK, "", "the holder, "+op)
	}
}

// leaseEvents are the messages of a lease holder about the task id, each with
// how its answer is read: the code, "" when it was accepted.
func leaseEvents(id string) map[string]struct {
	event  *workerv1.WorkerEvent
	answer func(*workerv1.ServerEvent) (code string, answered bool)
} {
	result := &workerv1.Result{TaskId: id, Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)}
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
	t.Parallel()
	const holder = "worker-with-a-name"
	s := suite.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id := hold(s, holder)
	for from, token := range namelessTokens(s) {
		// A name of blanks is one that no worker may have.
		for workerID, want := range map[string]codes.Code{"": codes.PermissionDenied, "  ": codes.InvalidArgument} {
			if _, _, err := s.StreamAs(ctx, token, workerID); status.Code(err) != want {
				t.Errorf("%s, Hello with worker_id %q: %v, want %s", from, workerID, err, want)
			}
		}
		// Hello names the worker, and every operation is that worker's.
		stream, as, err := s.StreamAs(ctx, token, "another-worker")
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
	stream, as, err := s.StreamAs(ctx, s.ScopedToken("tenant-a", []string{"codeq:result"}, []string{"*"}, func(claims map[string]any) { claims["sub"] = holder }), "")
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
