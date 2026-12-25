package worker

import (
	"context"
	"testing"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// How a worker hears over its stream that somebody has asked to cancel its task
// (ADR 0019), and how it stops one.

// cancelled is a task that workerID of tenantID holds and somebody has asked to
// cancel.
func cancelled(tenantID, workerID string) *domain.Task {
	return &domain.Task{ID: scopeTask, TenantID: tenantID, WorkerID: workerID, Status: domain.StatusInProgress, CancelReason: "withdrawn"}
}

// listening adds a session to sessions that has no writer: what it is told
// stays in its buffer, which has room for that many events.
func listening(sessions *Sessions, tenantID, workerID string, room int) *streamSession {
	sess := &streamSession{tenantID: tenantID, workerID: workerID, sendCh: make(chan *workerv1.ServerEvent, room)}
	sessions.add(sess)
	return sess
}

// TestACancelReachesOnlyTheHolder, on each of its streams. The same worker ID in
// another tenant is somebody else (ADR 0018 rule 2).
func TestACancelReachesOnlyTheHolder(t *testing.T) {
	sessions := NewSessions()
	holder := []*streamSession{listening(sessions, scopeTenant, scopeWorker, 1), listening(sessions, scopeTenant, scopeWorker, 1)}
	others := []*streamSession{
		listening(sessions, scopeTenant, "another-worker", 1),
		listening(sessions, "another-tenant", scopeWorker, 1),
		listening(sessions, "", scopeWorker, 1),
	}
	sessions.CancelTask(cancelled(scopeTenant, scopeWorker))
	for i, sess := range holder {
		if got := sent(t, sess).GetTaskCancel(); got.GetTaskId() != scopeTask || got.GetReason() != "withdrawn" {
			t.Errorf("stream %d of the holder got %+v", i, got)
		}
	}
	for _, sess := range others {
		if len(sess.sendCh) != 0 {
			t.Errorf("worker %q of tenant %q was told of a task it does not hold", sess.workerID, sess.tenantID)
		}
	}
}

// TestACancelWaitsForNoStream: whoever cancels a task must not wait for a worker
// that does not read. That stream misses the event, the others do not.
func TestACancelWaitsForNoStream(t *testing.T) {
	sessions := NewSessions()
	stuck, reading := listening(sessions, scopeTenant, scopeWorker, 0), listening(sessions, scopeTenant, scopeWorker, 1)
	sessions.CancelTask(cancelled(scopeTenant, scopeWorker)) // would block forever
	if len(stuck.sendCh) != 0 || len(reading.sendCh) != 1 {
		t.Fatalf("the stream without room has %d events and the other one %d; want 0 and 1", len(stuck.sendCh), len(reading.sendCh))
	}
}

// TestAStreamIsToldWhileItIsOpen, and no longer: once the worker has closed its
// side the server closes the way to it, and a cancel must not use that any more.
func TestAStreamIsToldWhileItIsOpen(t *testing.T) {
	claims := &auth.Claims{Subject: scopeWorker, EventTypes: []string{"*"}, Scopes: []string{auth.ScopeClaim}, Raw: map[string]any{"tenantId": scopeTenant}}
	srv := New(failingBackend{}, failingBackend{}, mapValidator{readyToken: claims}, nil, 60)
	srv.Sessions = NewSessions()
	for range 20 {
		stream := &readyStream{ctx: context.Background(), in: make(chan *workerv1.WorkerEvent, 1), sent: make(chan *workerv1.ServerEvent, 512)}
		ended := make(chan error, 1)
		go func() { ended <- srv.Stream(stream) }()
		stream.in <- &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: readyToken}}}
		if ack := stream.next(t).GetHelloAck(); ack == nil {
			t.Fatal("no HelloAck")
		}
		wait.Until(t, readyTimeout, "the worker to hear of a cancel", func() bool {
			srv.Sessions.CancelTask(cancelled(scopeTenant, scopeWorker))
			return len(stream.sent) > 0
		})
		// The stream closes while somebody asks again and again.
		asked := make(chan struct{})
		go func() {
			defer close(asked)
			for range 200 {
				srv.Sessions.CancelTask(cancelled(scopeTenant, scopeWorker))
			}
		}()
		close(stream.in)
		requireEnded(t, ended, nil)
		<-asked
		if len(srv.Sessions.open) != 0 {
			t.Fatalf("%d workers are listed after their stream ended", len(srv.Sessions.open))
		}
	}
}

// withdrawnBackend says that every task was cancelled, and takes results.
type withdrawnBackend struct {
	failingBackend
	results []domain.TaskStatus
}

func (b *withdrawnBackend) Heartbeat(context.Context, string, string, string, int) (coretask.Extended, error) {
	return coretask.Extended{CancelRequested: true}, nil
}

func (b *withdrawnBackend) Submit(_ context.Context, id string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	b.results = append(b.results, req.Status)
	return &domain.ResultRecord{TaskID: id, Status: req.Status}, nil
}

func (b *withdrawnBackend) BatchSubmit(_ context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	out := make([]domain.BatchSubmitResponse, len(items))
	for i, item := range items {
		b.results = append(b.results, item.SubmitResultRequest.Status)
		out[i].TaskID = item.TaskID
	}
	return out, nil
}

// TestAWorkerHearsWithItsHeartbeatAndStops: the ack of a heartbeat carries the
// request, and the stream takes a CANCELLED result, alone and in a batch.
func TestAWorkerHearsWithItsHeartbeatAndStops(t *testing.T) {
	ctx, sess, backend := context.Background(), scopedSession(t), &withdrawnBackend{}
	srv := &Server{Scheduler: backend, Results: backend}
	srv.handleHeartbeat(ctx, sess, &workerv1.Heartbeat{TaskId: scopeTask})
	if ack := sent(t, sess).GetHeartbeatAck(); !ack.GetOk() || !ack.GetCancelRequested() {
		t.Fatalf("heartbeat ack %+v; want ok and cancel_requested", ack)
	}
	stopped := &workerv1.Result{TaskId: scopeTask, Status: string(domain.StatusCancelled)}
	srv.handleResult(ctx, sess, stopped)
	if ack := sent(t, sess).GetResultAck(); !ack.GetOk() {
		t.Fatalf("result ack %+v", ack)
	}
	srv.handleResultBatch(ctx, sess, &workerv1.ResultBatch{Results: []*workerv1.Result{stopped}})
	if acks := sent(t, sess).GetResultAckBatch().GetAcks(); len(acks) != 1 || !acks[0].GetOk() {
		t.Fatalf("result batch acks %+v", acks)
	}
	if len(backend.results) != 2 || backend.results[0] != domain.StatusCancelled || backend.results[1] != domain.StatusCancelled {
		t.Fatalf("the service got results with %v", backend.results)
	}
}
