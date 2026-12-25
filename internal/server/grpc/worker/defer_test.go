package worker

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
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

func TestDeferAckSaysWhatBecameOfTheTask(t *testing.T) {
	task := &domain.Task{Deferrals: 4}
	for name, tc := range map[string]struct {
		returned coretask.Returned
		dlq      bool
	}{
		"deferred":                       {coretask.Returned{Task: task, DelaySeconds: 20, Deferred: true}, false},
		"no deferrals left":              {coretask.Returned{Task: task, DelaySeconds: 20}, false},
		"no deferrals and attempts left": {coretask.Returned{Task: task, DeadLettered: true}, true},
	} {
		backend := &deferringBackend{returned: tc.returned}
		sess := scopedSession(t)
		(&Server{Scheduler: backend}).handleDefer(context.Background(), sess, &workerpb.Defer{TaskId: scopeTask, DelaySeconds: 25, Reason: "no room"})
		ack := sent(t, sess).GetDeferAck()
		if ack == nil || !ack.Ok || ack.TaskId != scopeTask || ack.Code != "" || ack.ErrorMessage != "" ||
			ack.Deferrals != 4 || int(ack.AppliedDelaySeconds) != tc.returned.DelaySeconds || ack.Dlq != tc.dlq {
			t.Errorf("%s: ack %+v for %+v", name, ack, tc.returned)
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
	events []*workerpb.WorkerEvent
	refuse error
	mu     sync.Mutex
	sent   []*workerpb.ServerEvent
}

func (f *scriptedStream) Context() context.Context { return f.ctx }

func (f *scriptedStream) Recv() (*workerpb.WorkerEvent, error) {
	if len(f.events) == 0 {
		return nil, io.EOF
	}
	ev := f.events[0]
	f.events = f.events[1:]
	return ev, nil
}

func (f *scriptedStream) Send(ev *workerpb.ServerEvent) error {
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
		stream := &scriptedStream{ctx: context.Background(), events: []*workerpb.WorkerEvent{
			{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: "tok"}}},
			{Event: &workerpb.WorkerEvent_Defer{Defer: &workerpb.Defer{TaskId: scopeTask}}},
		}}
		if err := New(backend, nil, mapValidator{"tok": claims}, nil, 60).Stream(stream); err != nil {
			t.Fatalf("%s: %v", scope, err)
		}
		if len(stream.sent) != 2 {
			t.Fatalf("%s: the server sent %v, want the hello ack and one answer", scope, stream.sent)
		}
		answer := stream.sent[1]
		if (backend.calls == 1) != allowed || (answer.GetDeferAck() != nil) != allowed || (answer.GetError() != nil) == allowed {
			t.Errorf("%s: %d defers reached the scheduler, answer %v; want allowed=%v", scope, backend.calls, answer, allowed)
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
		wire *workerpb.Nack
		want coretask.Nack
	}{
		"a client that predates the options": {&workerpb.Nack{DelaySeconds: 5, Reason: "busy"}, coretask.Nack{DelaySeconds: 5, Reason: "busy"}},
		"retryable true":                     {&workerpb.Nack{Retryable: &yes}, coretask.Nack{}},
		"retryable false":                    {&workerpb.Nack{Retryable: &no, Reason: "no row"}, coretask.Nack{NotRetryable: true, Reason: "no row"}},
		"backoff":                            {&workerpb.Nack{Backoff: true, Reason: "busy"}, coretask.Nack{Backoff: true, Reason: "busy"}},
	} {
		if got := nackOf(tc.wire); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}
