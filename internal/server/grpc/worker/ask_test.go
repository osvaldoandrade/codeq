package worker

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// allScopes are the scopes of a worker that may send every message.
var allScopes = []string{auth.ScopeClaim, auth.ScopeResult, auth.ScopeHeartbeat, auth.ScopeNack, auth.ScopeAbandon}

// event is the event of a worker with this message in it.
func event(t *testing.T, message proto.Message) *workerv1.WorkerEvent {
	t.Helper()
	ev := &workerv1.WorkerEvent{}
	switch m := message.(type) {
	case *workerv1.Ready:
		ev.Event = &workerv1.WorkerEvent_Ready{Ready: m}
	case *workerv1.Result:
		ev.Event = &workerv1.WorkerEvent_Result{Result: m}
	case *workerv1.ResultBatch:
		ev.Event = &workerv1.WorkerEvent_ResultBatch{ResultBatch: m}
	case *workerv1.Nack:
		ev.Event = &workerv1.WorkerEvent_Nack{Nack: m}
	case *workerv1.Defer:
		ev.Event = &workerv1.WorkerEvent_Defer{Defer: m}
	case *workerv1.Heartbeat:
		ev.Event = &workerv1.WorkerEvent_Heartbeat{Heartbeat: m}
	case *workerv1.Progress:
		ev.Event = &workerv1.WorkerEvent_Progress{Progress: m}
	case *workerv1.Abandon:
		ev.Event = &workerv1.WorkerEvent_Abandon{Abandon: m}
	default:
		t.Fatalf("a worker sends no %T", message)
	}
	return ev
}

// handle lets srv take a message as the read loop of a stream and its crews do.
func handle(ctx context.Context, t *testing.T, srv *Server, sess *streamSession, message proto.Message) {
	t.Helper()
	ev := event(t, message)
	req := srv.requestOf(ctx, sess, ev)
	if err := srv.admit(sess, ev, req); err != nil {
		srv.tell(ctx, sess, ev, nil, err)
		return
	}
	answer, err := req.do(ctx)
	srv.tell(ctx, sess, ev, answer, err)
}

// ask lets srv take a message and returns the answer to it.
func ask(t *testing.T, srv *Server, sess *streamSession, message proto.Message) *workerv1.ServerEvent {
	t.Helper()
	handle(context.Background(), t, srv, sess, message)
	return sent(t, sess)
}

// refusalsIn returns the refusals that an event has: one for each result of a batch,
// and one for any other event, or nil when it says that all went well.
func refusalsIn(ev *workerv1.ServerEvent) []*workerv1.Refusal {
	if batch := ev.GetResultAckBatch(); batch != nil {
		refusals := make([]*workerv1.Refusal, len(batch.GetAcks()))
		for i, ack := range batch.GetAcks() {
			refusals[i] = ack.GetRefusal()
		}
		return refusals
	}
	for _, refusal := range []*workerv1.Refusal{
		ev.GetReadyRefused().GetRefusal(), ev.GetResultAck().GetRefusal(), ev.GetHeartbeatAck().GetRefusal(), ev.GetNackAck().GetRefusal(),
		ev.GetDeferAck().GetRefusal(), ev.GetAbandonAck().GetRefusal(), ev.GetProgressAck().GetRefusal(), ev.GetError().GetRefusal(),
	} {
		if refusal != nil {
			return []*workerv1.Refusal{refusal}
		}
	}
	return nil
}
