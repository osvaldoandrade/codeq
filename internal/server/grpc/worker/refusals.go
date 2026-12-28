package worker

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/ending"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/leaders"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file is about what the worker is told when the server does not do what a
// message asks for.

// Messages of a worker the stream refuses with invalid_request.
var (
	errAlreadyAuthenticated = domain.ErrInvalidRequest.Withf("the stream is already authenticated: Hello is only its first message")
	errUnknownEvent         = domain.ErrInvalidRequest.Withf("unknown event")
	errNilResult            = domain.ErrInvalidRequest.Withf("empty result")
	errInvalidStatus        = domain.ErrInvalidRequest.Withf("invalid 'status' (use COMPLETED, FAILED or CANCELLED)")
	errInvalidResultJSON    = domain.ErrInvalidRequest.Withf("invalid 'result_json' (use one JSON object)")
)

// refusalOf is e as the worker gets it.
func refusalOf(e *domain.Error) *workerv1.Refusal {
	refusal := &workerv1.Refusal{Code: e.Code, Message: e.Message}
	if wait, passes := domain.RetryAfter(e); passes {
		refusal.RetryAfter = durationpb.New(wait)
	}
	return refusal
}

// notLeader tells the worker that this node has no tasks to hand out, and where the
// leader takes workers. It returns the error that ends the stream.
func (s *streamSession) notLeader(guide *leaders.Guide) error {
	if err := s.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_Error{Error: &workerv1.ServerError{
		LeaderAddr: guide.Leader(s.ctx), Refusal: refusalOf(domain.ErrNotLeader),
	}}}); err != nil {
		return err
	}
	return ending.Because(codes.Unavailable, domain.ErrNotLeader)
}

// refused returns the answer to an event that the server does not do: the ack of
// its message, with why in it. An event without an ack gets a ServerError.
func refused(ev *workerv1.WorkerEvent, why *workerv1.Refusal) *workerv1.ServerEvent {
	out := &workerv1.ServerEvent{}
	switch e := ev.Event.(type) {
	case *workerv1.WorkerEvent_Ready:
		out.Event = &workerv1.ServerEvent_ReadyRefused{ReadyRefused: &workerv1.ReadyRefused{Refusal: why}}
	case *workerv1.WorkerEvent_Result:
		out.Event = &workerv1.ServerEvent_ResultAck{ResultAck: &workerv1.ResultAck{TaskId: e.Result.GetTaskId(), Refusal: why}}
	case *workerv1.WorkerEvent_ResultBatch:
		out.Event = &workerv1.ServerEvent_ResultAckBatch{ResultAckBatch: refusedBatch(e.ResultBatch, why)}
	case *workerv1.WorkerEvent_Heartbeat:
		out.Event = &workerv1.ServerEvent_HeartbeatAck{HeartbeatAck: &workerv1.HeartbeatAck{TaskId: e.Heartbeat.GetTaskId(), Refusal: why}}
	case *workerv1.WorkerEvent_Progress:
		out.Event = &workerv1.ServerEvent_ProgressAck{ProgressAck: &workerv1.ProgressAck{TaskId: e.Progress.GetTaskId(), Refusal: why}}
	case *workerv1.WorkerEvent_Nack:
		out.Event = &workerv1.ServerEvent_NackAck{NackAck: &workerv1.NackAck{TaskId: e.Nack.GetTaskId(), Refusal: why}}
	case *workerv1.WorkerEvent_Defer:
		out.Event = &workerv1.ServerEvent_DeferAck{DeferAck: &workerv1.DeferAck{TaskId: e.Defer.GetTaskId(), Refusal: why}}
	case *workerv1.WorkerEvent_Abandon:
		out.Event = &workerv1.ServerEvent_AbandonAck{AbandonAck: &workerv1.AbandonAck{TaskId: e.Abandon.GetTaskId(), Refusal: why}}
	default:
		out.Event = &workerv1.ServerEvent_Error{Error: &workerv1.ServerError{Refusal: why}}
	}
	return out
}

// refusedBatch refuses every result of a batch for the same reason.
func refusedBatch(batch *workerv1.ResultBatch, why *workerv1.Refusal) *workerv1.ResultAckBatch {
	acks := make([]*workerv1.ResultAck, len(batch.GetResults()))
	for i, r := range batch.GetResults() {
		acks[i] = &workerv1.ResultAck{TaskId: r.GetTaskId(), Refusal: why}
	}
	return &workerv1.ResultAckBatch{Acks: acks}
}
