package oldnames_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/oldnames"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// wire is a stream that hands each message to the client in read, as gRPC does: the
// client gets its bytes.
type wire struct {
	grpc.ServerStream
	read func(raw []byte) error
}

func (w wire) SendMsg(m any) error {
	message, ok := m.(proto.Message)
	if !ok {
		return fmt.Errorf("a stream cannot send a %T", m)
	}
	raw, err := proto.Marshal(message)
	if err != nil {
		return err
	}
	return w.read(raw)
}

// heard sends event on a stream that a client has opened by its old name, and
// returns what the client reads, in the type of into.
func heard[M proto.Message](t *testing.T, service func(func(grpc.ServerStream) error) *grpc.ServiceDesc, event proto.Message, into M) M {
	t.Helper()
	open := service(func(stream grpc.ServerStream) error { return stream.SendMsg(event) })
	client := wire{read: func(raw []byte) error { return proto.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(raw, into) }}
	if err := open.Streams[0].Handler(nil, client); err != nil {
		t.Fatalf("send %v: %v", event, err)
	}
	return into
}

// The events of a worker with a refusal in them, and what an old client reads.
func refusedWorkerEvents() map[*workerv1.ServerEvent]*workerpb.ServerEvent {
	const task, code, text = "t", "not_lease_owner", "not_lease_owner: another worker holds it"
	why := &workerv1.Refusal{Code: code, Message: "another worker holds it", RetryAfter: durationpb.New(1)}
	failed := &workerpb.ServerEvent{Event: &workerpb.ServerEvent_Error{Error: &workerpb.ServerError{Code: code, Message: why.Message}}}
	return map[*workerv1.ServerEvent]*workerpb.ServerEvent{
		{Event: &workerv1.ServerEvent_ReadyRefused{ReadyRefused: &workerv1.ReadyRefused{Refusal: why}}}: failed,
		{Event: &workerv1.ServerEvent_Error{Error: &workerv1.ServerError{Refusal: why}}}:                failed,
		{Event: &workerv1.ServerEvent_ResultAck{ResultAck: &workerv1.ResultAck{TaskId: task, Refusal: why}}}: {
			Event: &workerpb.ServerEvent_ResultAck{ResultAck: &workerpb.ResultAck{TaskId: task, Code: code, ErrorMessage: text}},
		},
		{Event: &workerv1.ServerEvent_ResultAckBatch{ResultAckBatch: &workerv1.ResultAckBatch{Acks: []*workerv1.ResultAck{{TaskId: task, Ok: true}, {TaskId: task, Refusal: why}}}}}: {
			Event: &workerpb.ServerEvent_ResultAckBatch{ResultAckBatch: &workerpb.ResultAckBatch{Acks: []*workerpb.ResultAck{{TaskId: task, Ok: true}, {TaskId: task, Code: code, ErrorMessage: text}}}},
		},
		{Event: &workerv1.ServerEvent_HeartbeatAck{HeartbeatAck: &workerv1.HeartbeatAck{TaskId: task, Refusal: why}}}: {
			Event: &workerpb.ServerEvent_HeartbeatAck{HeartbeatAck: &workerpb.HeartbeatAck{TaskId: task, Code: code, ErrorMessage: text}},
		},
		{Event: &workerv1.ServerEvent_NackAck{NackAck: &workerv1.NackAck{TaskId: task, Refusal: why}}}: {
			Event: &workerpb.ServerEvent_NackAck{NackAck: &workerpb.NackAck{TaskId: task, Code: code, ErrorMessage: text}},
		},
		{Event: &workerv1.ServerEvent_DeferAck{DeferAck: &workerv1.DeferAck{TaskId: task, Refusal: why}}}: {
			Event: &workerpb.ServerEvent_DeferAck{DeferAck: &workerpb.DeferAck{TaskId: task, Code: code, ErrorMessage: text}},
		},
		{Event: &workerv1.ServerEvent_AbandonAck{AbandonAck: &workerv1.AbandonAck{TaskId: task, Refusal: why}}}: {
			Event: &workerpb.ServerEvent_AbandonAck{AbandonAck: &workerpb.AbandonAck{TaskId: task, Code: code, ErrorMessage: text}},
		},
	}
}

// tasks returns a task as v1 has it and as an old client reads it, with something in
// every field that the old one has.
func tasks() (*workerv1.Task, *workerpb.Task) {
	at := func(minute int) *timestamppb.Timestamp {
		return timestamppb.New(time.Date(2026, 12, 28, 10, minute, 0, 250_000_000, time.UTC))
	}
	return &workerv1.Task{
			Id: "t", TenantId: "acme", Command: "render", Payload: []byte("1"), Priority: 1, Webhook: "https://hooks.example/1",
			Metadata: map[string]string{"owner": "billing"}, TraceParent: "parent", TraceState: "state",
			Status: "IN_PROGRESS", WorkerId: "w", LeaseUntil: at(3), Attempts: 2, MaxAttempts: 3, Deferrals: 4, MaxDeferrals: 5,
			CreatedAt: at(0), UpdatedAt: at(1), ExpiresAt: at(9), ConcurrencyKey: "customer-7", ConcurrencyLimit: 6,
			ClaimedAt: at(2), Progress: []byte("0.5"), DeduplicationKey: "nightly",
			DeadLetter: &workerv1.DeadLetter{SourceCommand: "encode", TaskId: "t-0", Attempts: 7, Error: "no disk", FailedAt: at(4), Path: []string{"scan"}},
		}, &workerpb.Task{
			Id: "t", TenantId: "acme", Command: "render", Payload: []byte("1"), Priority: 1, Webhook: "https://hooks.example/1",
			Metadata: map[string]string{"owner": "billing"}, TraceParent: "parent", TraceState: "state",
			Status: "IN_PROGRESS", WorkerId: "w", LeaseUntil: "2026-12-28T10:03:00.25Z", Attempts: 2, MaxAttempts: 3, Deferrals: 4, MaxDeferrals: 5,
			CreatedAt: at(0), UpdatedAt: at(1), ExpiresAt: at(9), ConcurrencyKey: "customer-7", ConcurrencyLimit: 6,
			DeadLetter: &workerpb.DeadLetter{SourceCommand: "encode", TaskId: "t-0", Attempts: 7, Error: "no disk", FailedAt: at(4)},
		}
}

// The other events of a worker that v1 has in other words, or not at all.
func otherWorkerEvents() map[*workerv1.ServerEvent]*workerpb.ServerEvent {
	const task = "t"
	assigned, wasAssigned := tasks()
	return map[*workerv1.ServerEvent]*workerpb.ServerEvent{
		{Event: &workerv1.ServerEvent_HelloAck{HelloAck: &workerv1.HelloAck{WorkerId: "w", TenantId: "acme", MaxMessageBytes: 9}}}: {
			Event: &workerpb.ServerEvent_HelloAck{HelloAck: &workerpb.HelloAck{WorkerId: "w", TenantId: "acme"}},
		},
		{Event: &workerv1.ServerEvent_Task{Task: &workerv1.TaskAssignment{Task: assigned}}}: {
			Event: &workerpb.ServerEvent_Task{Task: &workerpb.TaskAssignment{Task: wasAssigned}},
		},
		{Event: &workerv1.ServerEvent_TaskBatch{TaskBatch: &workerv1.TaskBatch{Tasks: []*workerv1.Task{{Id: task}, assigned}}}}: {
			Event: &workerpb.ServerEvent_TaskBatch{TaskBatch: &workerpb.TaskBatch{Tasks: []*workerpb.Task{{Id: task}, wasAssigned}}},
		},
		{Event: &workerv1.ServerEvent_TaskCancel{TaskCancel: &workerv1.TaskCancel{TaskId: task, Reason: "too late"}}}: {
			Event: &workerpb.ServerEvent_TaskCancel{TaskCancel: &workerpb.TaskCancel{TaskId: task, Reason: "too late"}},
		},
		{Event: &workerv1.ServerEvent_Drain{Drain: &workerv1.Drain{GraceSeconds: 15, LeaderAddr: "n2:9091"}}}: {
			Event: &workerpb.ServerEvent_Drain{Drain: &workerpb.Drain{GraceSeconds: 15}},
		},
		{Event: &workerv1.ServerEvent_ResultAck{ResultAck: &workerv1.ResultAck{TaskId: task, Ok: true}}}: {
			Event: &workerpb.ServerEvent_ResultAck{ResultAck: &workerpb.ResultAck{TaskId: task, Ok: true}},
		},
		{Event: &workerv1.ServerEvent_HeartbeatAck{HeartbeatAck: &workerv1.HeartbeatAck{TaskId: task, Ok: true, CancelRequested: true, LeaseUntil: assigned.GetLeaseUntil()}}}: {
			Event: &workerpb.ServerEvent_HeartbeatAck{HeartbeatAck: &workerpb.HeartbeatAck{TaskId: task, Ok: true, CancelRequested: true}},
		},
		{Event: &workerv1.ServerEvent_NackAck{NackAck: &workerv1.NackAck{TaskId: task, Ok: true, AppliedDelaySeconds: 3, Status: "requeued"}}}: {
			Event: &workerpb.ServerEvent_NackAck{NackAck: &workerpb.NackAck{TaskId: task, Ok: true, AppliedDelaySeconds: 3}},
		},
		{Event: &workerv1.ServerEvent_NackAck{NackAck: &workerv1.NackAck{TaskId: task, Ok: true, Status: "dlq"}}}: {
			Event: &workerpb.ServerEvent_NackAck{NackAck: &workerpb.NackAck{TaskId: task, Ok: true, Dlq: true}},
		},
		{Event: &workerv1.ServerEvent_DeferAck{DeferAck: &workerv1.DeferAck{TaskId: task, Ok: true, AppliedDelaySeconds: 3, Deferrals: 2, Status: "deferred"}}}: {
			Event: &workerpb.ServerEvent_DeferAck{DeferAck: &workerpb.DeferAck{TaskId: task, Ok: true, AppliedDelaySeconds: 3, Deferrals: 2}},
		},
		{Event: &workerv1.ServerEvent_DeferAck{DeferAck: &workerv1.DeferAck{TaskId: task, Ok: true, Deferrals: 2, Status: "dlq"}}}: {
			Event: &workerpb.ServerEvent_DeferAck{DeferAck: &workerpb.DeferAck{TaskId: task, Ok: true, Deferrals: 2, Dlq: true}},
		},
		{Event: &workerv1.ServerEvent_AbandonAck{AbandonAck: &workerv1.AbandonAck{TaskId: task, Ok: true, Status: "dlq"}}}: {
			Event: &workerpb.ServerEvent_AbandonAck{AbandonAck: &workerpb.AbandonAck{TaskId: task, Ok: true}},
		},
	}
}

func producerEvents() map[*producerv1.ServerEvent]*producerpb.ServerEvent {
	const code, text = "task_id_conflict", "task_id_conflict: the task ID is taken"
	why := &producerv1.Refusal{Code: code, Message: "the task ID is taken"}
	refused, wasRefused := &producerv1.CreateAck{Seq: 7, Refusal: why}, &producerpb.CreateAck{Seq: 7, Code: code, ErrorMessage: text}
	created, wasCreated := &producerv1.CreateAck{Seq: 8, Ok: true, TaskId: "t"}, &producerpb.CreateAck{Seq: 8, Ok: true, TaskId: "t"}
	return map[*producerv1.ServerEvent]*producerpb.ServerEvent{
		{Event: &producerv1.ServerEvent_HelloAck{HelloAck: &producerv1.HelloAck{TenantId: "acme", Subject: "p", MaxMessageBytes: 9}}}: {
			Event: &producerpb.ServerEvent_HelloAck{HelloAck: &producerpb.HelloAck{TenantId: "acme", Subject: "p"}},
		},
		{Event: &producerv1.ServerEvent_Error{Error: &producerv1.ServerError{Refusal: why}}}: {
			Event: &producerpb.ServerEvent_Error{Error: &producerpb.ServerError{Code: code, Message: why.Message}},
		},
		{Event: &producerv1.ServerEvent_Drain{Drain: &producerv1.Drain{GraceSeconds: 15, LeaderAddr: "n2:9092"}}}: {
			Event: &producerpb.ServerEvent_Drain{Drain: &producerpb.Drain{GraceSeconds: 15}},
		},
		{Event: &producerv1.ServerEvent_CreateAck{CreateAck: refused}}: {Event: &producerpb.ServerEvent_CreateAck{CreateAck: wasRefused}},
		{Event: &producerv1.ServerEvent_CreateAck{CreateAck: created}}: {Event: &producerpb.ServerEvent_CreateAck{CreateAck: wasCreated}},
		{Event: &producerv1.ServerEvent_CreateAckBatch{CreateAckBatch: &producerv1.CreateAckBatch{Acks: []*producerv1.CreateAck{created, refused}}}}: {
			Event: &producerpb.ServerEvent_CreateAckBatch{CreateAckBatch: &producerpb.CreateAckBatch{Acks: []*producerpb.CreateAck{wasCreated, wasRefused}}},
		},
	}
}

func TestAnOldClientReadsWhatTheServerSays(t *testing.T) {
	t.Parallel()
	for _, events := range []map[*workerv1.ServerEvent]*workerpb.ServerEvent{refusedWorkerEvents(), otherWorkerEvents()} {
		for event, want := range events {
			if got := heard(t, oldnames.Worker, event, &workerpb.ServerEvent{}); !proto.Equal(got, want) {
				t.Errorf("an old worker reads %v as %v, want %v", event, got, want)
			}
		}
	}
	for event, want := range producerEvents() {
		if got := heard(t, oldnames.Producer, event, &producerpb.ServerEvent{}); !proto.Equal(got, want) {
			t.Errorf("an old producer reads %v as %v, want %v", event, got, want)
		}
	}
}

// TestAnOldWorkerHearsOfAMissingScopeInAServerError: that is what workerpb.proto says
// of the code forbidden, and v1 has it in the ack of the message.
func TestAnOldWorkerHearsOfAMissingScopeInAServerError(t *testing.T) {
	t.Parallel()
	const code, text = "forbidden", "the token lacks the scope codeq:nack"
	want := &workerpb.ServerEvent{Event: &workerpb.ServerEvent_Error{Error: &workerpb.ServerError{Code: code, Message: text}}}
	for event := range refusedWorkerEvents() {
		for _, why := range refusalsIn(event.ProtoReflect()) {
			proto.Reset(why)
			proto.Merge(why, &workerv1.Refusal{Code: code, Message: text})
		}
		if batch := event.GetResultAckBatch(); batch != nil {
			batch.Acks = batch.Acks[1:] // the scope is missing for the whole batch
		}
		if got := heard(t, oldnames.Worker, event, &workerpb.ServerEvent{}); !proto.Equal(got, want) {
			t.Errorf("an old worker reads %v as %v, want %v", event, got, want)
		}
	}
}

// refusalsIn returns the Refusals that are somewhere in message.
func refusalsIn(message protoreflect.Message) []proto.Message {
	if message.Descriptor().Name() == "Refusal" {
		return []proto.Message{message.Interface()}
	}
	var found []proto.Message
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		switch {
		case field.Message() == nil || field.IsMap():
		case field.IsList():
			for i := range value.List().Len() {
				found = append(found, refusalsIn(value.List().Get(i).Message())...)
			}
		default:
			found = append(found, refusalsIn(value.Message())...)
		}
		return true
	})
	return found
}

// TestWhatV1SaysInAnotherFieldIsTranslated: v1 reserves the numbers of the old
// fields that it does not have, and an old client still finds something in each.
func TestWhatV1SaysInAnotherFieldIsTranslated(t *testing.T) {
	t.Parallel()
	for _, files := range [][2]protoreflect.FileDescriptor{
		{workerpb.File_workerpb_proto, workerv1.File_codeq_worker_v1_worker_proto},
		{producerpb.File_producerpb_proto, producerv1.File_codeq_producer_v1_producer_proto},
	} {
		var reserved []string
		for i := range files[0].Messages().Len() {
			was := files[0].Messages().Get(i)
			is := files[1].Messages().ByName(was.Name())
			for j := range was.Fields().Len() {
				if field := was.Fields().Get(j); is.ReservedRanges().Has(field.Number()) {
					reserved = append(reserved, string(field.FullName()))
				}
			}
		}
		if len(reserved) == 0 {
			t.Errorf("%s reserves nothing; then this test and the translation can go", files[1].Path())
		}
		translated := translatedFields(t)
		for _, field := range reserved {
			if !slices.Contains(translated, field) {
				t.Errorf("no old client finds anything in %s, which v1 says in another field", field)
			}
		}
	}
}

// TestNothingOfAnOldEventIsForgotten: most events are built anew for an old client, one
// field after another. So it has to find something in each field that its package has
// for an event of the server.
func TestNothingOfAnOldEventIsForgotten(t *testing.T) {
	t.Parallel()
	translated := translatedFields(t)
	for _, file := range []protoreflect.FileDescriptor{workerpb.File_workerpb_proto, producerpb.File_producerpb_proto} {
		for _, field := range fieldsBelow(file.Messages().ByName("ServerEvent")) {
			if !slices.Contains(translated, field) {
				t.Errorf("no old client finds anything in %s", field)
			}
		}
	}
}

// fieldsBelow returns the names of the fields of message and of the messages in it that
// are ours.
func fieldsBelow(message protoreflect.MessageDescriptor) []string {
	var names []string
	for i := range message.Fields().Len() {
		field := message.Fields().Get(i)
		names = append(names, string(field.FullName()))
		if inner := field.Message(); inner != nil && !field.IsMap() && inner.ParentFile() == message.ParentFile() {
			names = append(names, fieldsBelow(inner)...)
		}
	}
	return names
}

// translatedFields returns the fields that old clients find something in, over all
// the events above.
func translatedFields(t *testing.T) []string {
	t.Helper()
	var found []string
	for _, events := range []map[*workerv1.ServerEvent]*workerpb.ServerEvent{refusedWorkerEvents(), otherWorkerEvents()} {
		for event := range events {
			found = append(found, fieldsIn(heard(t, oldnames.Worker, event, &workerpb.ServerEvent{}).ProtoReflect())...)
		}
	}
	for event := range producerEvents() {
		found = append(found, fieldsIn(heard(t, oldnames.Producer, event, &producerpb.ServerEvent{}).ProtoReflect())...)
	}
	return found
}

// fieldsIn returns the names of the fields that are set somewhere in message.
func fieldsIn(message protoreflect.Message) []string {
	var found []string
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		found = append(found, string(field.FullName()))
		switch {
		case field.Message() == nil || field.IsMap():
		case field.IsList():
			for i := range value.List().Len() {
				found = append(found, fieldsIn(value.List().Get(i).Message())...)
			}
		default:
			found = append(found, fieldsIn(value.Message())...)
		}
		return true
	})
	return found
}
