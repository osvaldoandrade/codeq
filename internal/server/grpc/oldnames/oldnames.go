// Package oldnames serves the streams under the names they had before v0.9.0,
// workerpb.WorkerStream and producerpb.ProducerStream, to the clients that still
// open them so.
//
// A gRPC call is the name of a method and the bytes of its messages. What the
// packages codeq.worker.v1 and codeq.producer.v1 have from the old ones is there
// under the same numbers. So the server reads what an old client sends with the
// types of v1, and an old client reads most of what the server sends. Two things are
// different: v1 has a message for the refusals, where the old packages have a code and
// a text in every ack, and the lease of a task ends at a time, where they have a text.
// This package puts them there.
//
// The test of this package holds the files to that: whatever is added to an old one
// has to be in v1 too, or be translated here.
//
// The release after v0.9.0 removes this package together with the two old ones.
package oldnames

import (
	"google.golang.org/grpc"
	"google.golang.org/protobuf/reflect/protoreflect"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Worker is the service workerpb.WorkerStream. open gets each stream and sends the
// events of v1 on it.
func Worker(open func(grpc.ServerStream) error) *grpc.ServiceDesc {
	return service(workerpb.File_workerpb_proto, func(stream grpc.ServerStream) error {
		return open(workerStream{stream})
	})
}

// Producer is the service producerpb.ProducerStream. open gets each stream and sends
// the events of v1 on it.
func Producer(open func(grpc.ServerStream) error) *grpc.ServiceDesc {
	return service(producerpb.File_producerpb_proto, func(stream grpc.ServerStream) error {
		return open(producerStream{stream})
	})
}

// service is the one service of file, with its one method.
func service(file protoreflect.FileDescriptor, open func(grpc.ServerStream) error) *grpc.ServiceDesc {
	streams := file.Services().Get(0)
	return &grpc.ServiceDesc{
		ServiceName: string(streams.FullName()),
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    string(streams.Methods().Get(0).Name()),
			Handler:       func(_ any, stream grpc.ServerStream) error { return open(stream) },
			ServerStreams: true,
			ClientStreams: true,
		}},
		Metadata: file.Path(),
	}
}

type workerStream struct{ grpc.ServerStream }

// SendMsg sends an event of codeq.worker.v1 as one of workerpb.
func (s workerStream) SendMsg(m any) error {
	if ev, ok := m.(*workerv1.ServerEvent); ok {
		m = workerEvent(ev)
	}
	return s.ServerStream.SendMsg(m)
}

type producerStream struct{ grpc.ServerStream }

// SendMsg sends an event of codeq.producer.v1 as one of producerpb.
func (s producerStream) SendMsg(m any) error {
	if ev, ok := m.(*producerv1.ServerEvent); ok {
		m = producerEvent(ev)
	}
	return s.ServerStream.SendMsg(m)
}

// refusal is a Refusal of either package.
type refusal interface {
	GetCode() string
	GetMessage() string
}

// text is what the old acks have next to the code. It starts with the code, for the
// clients that are older than the field for it.
func text(why refusal) string {
	if why.GetCode() == "" {
		return ""
	}
	return (&domain.Error{Code: why.GetCode(), Message: why.GetMessage()}).Error()
}

// deadLettered is the status of a task that has had its last delivery.
const deadLettered = "dlq"

// workerEvent returns the event of workerpb that says what ev says.
func workerEvent(ev *workerv1.ServerEvent) any {
	switch e := ev.Event.(type) {
	case *workerv1.ServerEvent_Task:
		return &workerpb.ServerEvent{Event: &workerpb.ServerEvent_Task{Task: &workerpb.TaskAssignment{Task: task(e.Task.GetTask())}}}
	case *workerv1.ServerEvent_TaskBatch:
		tasks := make([]*workerpb.Task, len(e.TaskBatch.GetTasks()))
		for i, t := range e.TaskBatch.GetTasks() {
			tasks[i] = task(t)
		}
		return &workerpb.ServerEvent{Event: &workerpb.ServerEvent_TaskBatch{TaskBatch: &workerpb.TaskBatch{Tasks: tasks}}}
	case *workerv1.ServerEvent_ReadyRefused:
		return workerError(e.ReadyRefused.GetRefusal())
	case *workerv1.ServerEvent_Error:
		return workerError(e.Error.GetRefusal())
	}
	ack, why := workerAck(ev)
	switch {
	case ack == nil:
		return ev // it is the same in both
	case why.GetCode() == domain.ErrForbidden.Code:
		// The token lacks the scope for the message. An old client gets that as a
		// ServerError, whatever it has sent.
		return workerError(why)
	default:
		return ack
	}
}

// task returns the old form of t. What v1 has more is left out.
func task(t *workerv1.Task) *workerpb.Task {
	old := &workerpb.Task{
		Id: t.GetId(), TenantId: t.GetTenantId(), Command: t.GetCommand(), Payload: t.GetPayload(), Priority: t.GetPriority(),
		Webhook: t.GetWebhook(), Metadata: t.GetMetadata(), TraceParent: t.GetTraceParent(), TraceState: t.GetTraceState(),
		Status: t.GetStatus(), WorkerId: t.GetWorkerId(),
		Attempts: t.GetAttempts(), MaxAttempts: t.GetMaxAttempts(), Deferrals: t.GetDeferrals(), MaxDeferrals: t.GetMaxDeferrals(),
		CreatedAt: t.GetCreatedAt(), UpdatedAt: t.GetUpdatedAt(), ExpiresAt: t.GetExpiresAt(),
		ConcurrencyKey: t.GetConcurrencyKey(), ConcurrencyLimit: t.GetConcurrencyLimit(),
	}
	if until := t.GetLeaseUntil(); until != nil {
		old.LeaseUntil = coretask.LeaseText(until.AsTime())
	}
	if origin := t.GetDeadLetter(); origin != nil {
		old.DeadLetter = &workerpb.DeadLetter{
			SourceCommand: origin.GetSourceCommand(), TaskId: origin.GetTaskId(), Attempts: origin.GetAttempts(),
			Error: origin.GetError(), FailedAt: origin.GetFailedAt(),
		}
	}
	return old
}

// workerAck returns the old form of an ack and why it is a refusal, if it is one. It
// returns nil for an event that is no ack.
func workerAck(ev *workerv1.ServerEvent) (out *workerpb.ServerEvent, why *workerv1.Refusal) {
	out = &workerpb.ServerEvent{}
	switch e := ev.Event.(type) {
	case *workerv1.ServerEvent_ResultAck:
		why = e.ResultAck.GetRefusal()
		out.Event = &workerpb.ServerEvent_ResultAck{ResultAck: resultAck(e.ResultAck)}
	case *workerv1.ServerEvent_ResultAckBatch:
		var acks *workerpb.ResultAckBatch
		acks, why = resultAckBatch(e.ResultAckBatch)
		out.Event = &workerpb.ServerEvent_ResultAckBatch{ResultAckBatch: acks}
	case *workerv1.ServerEvent_HeartbeatAck:
		ack := e.HeartbeatAck
		why = ack.GetRefusal()
		out.Event = &workerpb.ServerEvent_HeartbeatAck{HeartbeatAck: &workerpb.HeartbeatAck{
			TaskId: ack.GetTaskId(), Ok: ack.GetOk(), CancelRequested: ack.GetCancelRequested(),
			Code: why.GetCode(), ErrorMessage: text(why),
		}}
	case *workerv1.ServerEvent_NackAck:
		ack := e.NackAck
		why = ack.GetRefusal()
		out.Event = &workerpb.ServerEvent_NackAck{NackAck: &workerpb.NackAck{
			TaskId: ack.GetTaskId(), Ok: ack.GetOk(), AppliedDelaySeconds: ack.GetAppliedDelaySeconds(),
			Dlq: ack.GetStatus() == deadLettered, Code: why.GetCode(), ErrorMessage: text(why),
		}}
	case *workerv1.ServerEvent_DeferAck:
		ack := e.DeferAck
		why = ack.GetRefusal()
		out.Event = &workerpb.ServerEvent_DeferAck{DeferAck: &workerpb.DeferAck{
			TaskId: ack.GetTaskId(), Ok: ack.GetOk(), AppliedDelaySeconds: ack.GetAppliedDelaySeconds(), Deferrals: ack.GetDeferrals(),
			Dlq: ack.GetStatus() == deadLettered, Code: why.GetCode(), ErrorMessage: text(why),
		}}
	case *workerv1.ServerEvent_AbandonAck:
		ack := e.AbandonAck
		why = ack.GetRefusal()
		out.Event = &workerpb.ServerEvent_AbandonAck{AbandonAck: &workerpb.AbandonAck{
			TaskId: ack.GetTaskId(), Ok: ack.GetOk(), Code: why.GetCode(), ErrorMessage: text(why),
		}}
	default:
		return nil, nil
	}
	return out, why
}

func resultAck(ack *workerv1.ResultAck) *workerpb.ResultAck {
	why := ack.GetRefusal()
	return &workerpb.ResultAck{TaskId: ack.GetTaskId(), Ok: ack.GetOk(), Code: why.GetCode(), ErrorMessage: text(why)}
}

// resultAckBatch returns the old form of batch, and the refusal of its last ack.
func resultAckBatch(batch *workerv1.ResultAckBatch) (old *workerpb.ResultAckBatch, last *workerv1.Refusal) {
	old = &workerpb.ResultAckBatch{Acks: make([]*workerpb.ResultAck, len(batch.GetAcks()))}
	for i, ack := range batch.GetAcks() {
		old.Acks[i], last = resultAck(ack), ack.GetRefusal()
	}
	return old, last
}

func workerError(why refusal) *workerpb.ServerEvent {
	return &workerpb.ServerEvent{Event: &workerpb.ServerEvent_Error{
		Error: &workerpb.ServerError{Code: why.GetCode(), Message: why.GetMessage()},
	}}
}

// producerEvent returns the event of producerpb that says what ev says.
func producerEvent(ev *producerv1.ServerEvent) any {
	switch e := ev.Event.(type) {
	case *producerv1.ServerEvent_Error:
		why := e.Error.GetRefusal()
		return &producerpb.ServerEvent{Event: &producerpb.ServerEvent_Error{
			Error: &producerpb.ServerError{Code: why.GetCode(), Message: why.GetMessage()},
		}}
	case *producerv1.ServerEvent_CreateAck:
		return &producerpb.ServerEvent{Event: &producerpb.ServerEvent_CreateAck{CreateAck: createAck(e.CreateAck)}}
	case *producerv1.ServerEvent_CreateAckBatch:
		acks := make([]*producerpb.CreateAck, len(e.CreateAckBatch.GetAcks()))
		for i, ack := range e.CreateAckBatch.GetAcks() {
			acks[i] = createAck(ack)
		}
		return &producerpb.ServerEvent{Event: &producerpb.ServerEvent_CreateAckBatch{CreateAckBatch: &producerpb.CreateAckBatch{Acks: acks}}}
	default:
		return ev // it is the same in both
	}
}

func createAck(ack *producerv1.CreateAck) *producerpb.CreateAck {
	why := ack.GetRefusal()
	return &producerpb.CreateAck{Seq: ack.GetSeq(), Ok: ack.GetOk(), TaskId: ack.GetTaskId(), Code: why.GetCode(), ErrorMessage: text(why)}
}
