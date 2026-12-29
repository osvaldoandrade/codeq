package worker

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// deferringBackend is a Scheduler that answers every defer with returned and
// records what it was asked.
type deferringBackend struct {
	Scheduler
	returned     coretask.Returned
	calls        int
	delaySeconds int
	reason       string
}

func (b *deferringBackend) DeferTask(_ context.Context, _, _, _ string, delaySeconds int, reason string) (coretask.Returned, error) {
	b.calls++
	b.delaySeconds, b.reason = delaySeconds, reason
	return b.returned, nil
}

func (b *deferringBackend) NackTask(context.Context, string, string, string, coretask.Nack) (coretask.Returned, error) {
	return b.returned, nil
}

func (b *deferringBackend) Abandon(context.Context, string, string, string) (coretask.Returned, error) {
	return b.returned, nil
}

// TestTheAckOfAReturnSaysWhatBecameOfTheTask: in the words of the HTTP API.
func TestTheAckOfAReturnSaysWhatBecameOfTheTask(t *testing.T) {
	task := &domain.Task{Deferrals: 4}
	for name, tc := range map[string]struct {
		returned                coretask.Returned
		deferral, nack, abandon string
	}{
		"the delivery was undone":     {coretask.Returned{Task: task, DelaySeconds: 20, Deferred: true}, "deferred", "requeued", "requeued"},
		"the delivery counted":        {coretask.Returned{Task: task, DelaySeconds: 20}, "requeued", "requeued", "requeued"},
		"it was the last delivery":    {coretask.Returned{Task: task, DeadLettered: true}, "dlq", "dlq", "dlq"},
		"somebody asked to cancel it": {coretask.Returned{Task: task, Cancelled: true}, "cancelled", "cancelled", "cancelled"},
	} {
		backend := &deferringBackend{returned: tc.returned}
		srv, sess := &Server{Scheduler: backend}, scopedSession(t)
		delay := int32(tc.returned.DelaySeconds)
		for _, c := range []struct {
			message proto.Message
			want    *workerv1.ServerEvent
		}{
			{&workerv1.Defer{TaskId: scopeTask, DelaySeconds: 25, Reason: "no room"}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_DeferAck{DeferAck: &workerv1.DeferAck{TaskId: scopeTask, Ok: true, Deferrals: 4, AppliedDelaySeconds: delay, Status: tc.deferral}}}},
			{&workerv1.Nack{TaskId: scopeTask}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_NackAck{NackAck: &workerv1.NackAck{TaskId: scopeTask, Ok: true, AppliedDelaySeconds: delay, Status: tc.nack}}}},
			{&workerv1.Abandon{TaskId: scopeTask}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_AbandonAck{AbandonAck: &workerv1.AbandonAck{TaskId: scopeTask, Ok: true, Status: tc.abandon}}}},
		} {
			if got := ask(t, srv, sess, c.message); !proto.Equal(got, c.want) {
				t.Errorf("%s: %T is answered with %v, want %v", name, c.message, got, c.want)
			}
		}
		if backend.delaySeconds != 25 || backend.reason != "no room" {
			t.Errorf("%s: the scheduler was asked for a delay of %d and the reason %q", name, backend.delaySeconds, backend.reason)
		}
	}
}

// scriptedStream replays events, then ends, and records what the server
// sends. refuse, when set, is the error of every Send that carries tasks.
type scriptedStream struct {
	grpc.ServerStream
	ctx    context.Context
	events []*workerv1.WorkerEvent
	refuse error
	mu     sync.Mutex
	sent   []*workerv1.ServerEvent
}

func (f *scriptedStream) Context() context.Context { return f.ctx }

func (f *scriptedStream) Recv() (*workerv1.WorkerEvent, error) {
	if len(f.events) == 0 {
		return nil, io.EOF
	}
	ev := f.events[0]
	f.events = f.events[1:]
	return ev, nil
}

func (f *scriptedStream) Send(ev *workerv1.ServerEvent) error {
	if f.refuse != nil && (ev.GetTask() != nil || ev.GetTaskBatch() != nil) {
		return f.refuse
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, ev)
	return nil
}

// TestDeferNeedsTheNackScope: no key has to be issued again for defer, and a
// session that may not nack may not defer.
func TestDeferNeedsTheNackScope(t *testing.T) {
	for scope, allowed := range map[string]bool{"codeq:nack": true, "codeq:abandon": false} {
		backend := &deferringBackend{returned: coretask.Returned{Deferred: true}}
		claims := &auth.Claims{Subject: "w", Scopes: []string{scope}, EventTypes: []string{"*"}, Raw: map[string]any{"tenantId": "local-tenant"}}
		stream := &scriptedStream{ctx: context.Background(), events: []*workerv1.WorkerEvent{
			{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "tok"}}},
			{Event: &workerv1.WorkerEvent_Defer{Defer: &workerv1.Defer{TaskId: scopeTask}}},
		}}
		if err := New(backend, nil, mapValidator{"tok": claims}, nil, 60).Stream(stream); err != nil {
			t.Fatalf("%s: %v", scope, err)
		}
		if len(stream.sent) != 2 {
			t.Fatalf("%s: the server sent %v, want the hello ack and one answer", scope, stream.sent)
		}
		ack := stream.sent[1].GetDeferAck()
		if (backend.calls == 1) != allowed || ack.GetTaskId() != scopeTask || ack.GetOk() != allowed || (ack.GetRefusal().GetCode() == domain.ErrForbidden.Code) == allowed {
			t.Errorf("%s: %d defers reached the scheduler, answer %v; want allowed=%v", scope, backend.calls, stream.sent[1], allowed)
		}
	}
}

func TestTaskToProtoCarriesTheAccounting(t *testing.T) {
	got := taskToProto(&domain.Task{Attempts: 2, MaxAttempts: 5, Deferrals: 3, MaxDeferrals: 9})
	if got.Attempts != 2 || got.MaxAttempts != 5 || got.Deferrals != 3 || got.MaxDeferrals != 9 {
		t.Fatalf("task on the wire: %+v", got)
	}
}

func TestTaskToProtoCarriesMetadataAndTrace(t *testing.T) {
	got := taskToProto(&domain.Task{Metadata: map[string]string{"owner": "billing"}, TraceParent: "parent", TraceState: "state"})
	if len(got.Metadata) != 1 || got.Metadata["owner"] != "billing" || got.TraceParent != "parent" || got.TraceState != "state" {
		t.Fatalf("task on the wire: %+v", got)
	}
}

// TestTaskToProtoCarriesTheDeadLetter: a worker of a dead-letter topic is told
// which task failed. Any other task says nothing about it.
func TestTaskToProtoCarriesTheDeadLetter(t *testing.T) {
	failed := time.Date(2026, 12, 25, 10, 0, 0, 5, time.UTC)
	got := taskToProto(&domain.Task{DeadLetter: &domain.DeadLetter{SourceCommand: "render", TaskID: "task-1", Attempts: 3, Error: "no disk", FailedAt: failed}}).DeadLetter
	if got.GetSourceCommand() != "render" || got.GetTaskId() != "task-1" || got.GetAttempts() != 3 || got.GetError() != "no disk" || !got.GetFailedAt().AsTime().Equal(failed) {
		t.Errorf("dead letter on the wire: %+v", got)
	}
	if got := taskToProto(&domain.Task{}).DeadLetter; got != nil {
		t.Errorf("a task that nobody failed comes from %+v", got)
	}
}

func TestTaskToProtoCarriesTheConcurrencyKey(t *testing.T) {
	got := taskToProto(&domain.Task{ConcurrencyKey: "customer-7", ConcurrencyLimit: 2})
	if got.ConcurrencyKey != "customer-7" || got.ConcurrencyLimit != 2 {
		t.Fatalf("task on the wire: %+v", got)
	}
}

// TestNackOptionsOnTheWire: a client that predates retryable sends none, and
// that must not dead-letter its tasks.
func TestNackOptionsOnTheWire(t *testing.T) {
	yes, no := true, false
	for name, tc := range map[string]struct {
		wire *workerv1.Nack
		want coretask.Nack
	}{
		"a client that predates the options": {&workerv1.Nack{DelaySeconds: 5, Reason: "busy"}, coretask.Nack{DelaySeconds: 5, Reason: "busy"}},
		"retryable true":                     {&workerv1.Nack{Retryable: &yes}, coretask.Nack{}},
		"retryable false":                    {&workerv1.Nack{Retryable: &no, Reason: "no row"}, coretask.Nack{NotRetryable: true, Reason: "no row"}},
		"backoff":                            {&workerv1.Nack{Backoff: true, Reason: "busy"}, coretask.Nack{Backoff: true, Reason: "busy"}},
	} {
		if got := nackOf(tc.wire); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}
