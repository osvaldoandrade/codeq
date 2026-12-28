package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// failingBackend fails every call with err. short makes the batch submit
// answer for no item.
type failingBackend struct {
	err   error
	short bool
}

func (b failingBackend) AwaitTask(_, _ context.Context, _ string, _ []domain.Command, _ int, _ string) (*domain.Task, error) {
	return nil, b.err
}

func (b failingBackend) AwaitManyTasks(_, _ context.Context, _ string, _ []domain.Command, _, _ int, _ string) ([]*domain.Task, error) {
	return nil, b.err
}
func (b failingBackend) ReleaseClaims(context.Context, []*domain.Task) {}
func (b failingBackend) Heartbeat(context.Context, string, string, string, int) (coretask.Extended, error) {
	return coretask.Extended{}, b.err
}

func (b failingBackend) ReportProgress(context.Context, string, string, string, json.RawMessage) (bool, error) {
	return false, b.err
}

func (b failingBackend) Abandon(context.Context, string, string, string) (coretask.Returned, error) {
	return coretask.Returned{}, b.err
}

func (b failingBackend) DeferTask(context.Context, string, string, string, int, string) (coretask.Returned, error) {
	return coretask.Returned{}, b.err
}

func (b failingBackend) NackTask(context.Context, string, string, string, coretask.Nack) (coretask.Returned, error) {
	return coretask.Returned{}, b.err
}

func (b failingBackend) Submit(context.Context, string, domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	return nil, b.err
}

func (b failingBackend) BatchSubmit(_ context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	if b.short {
		return nil, b.err
	}
	out := make([]domain.BatchSubmitResponse, len(items))
	for i, item := range items {
		out[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Err: b.err}
	}
	return out, b.err
}

func completed(taskID string) *workerv1.Result {
	return &workerv1.Result{TaskId: taskID, Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)}
}

// everyMessage is one message of each kind that a worker sends after Hello. A Ready is
// there twice, for one task and for several.
func everyMessage() []proto.Message {
	return []proto.Message{
		&workerv1.Ready{Commands: []string{"render"}},
		&workerv1.Ready{Commands: []string{"render"}, Count: 5},
		completed("t"),
		&workerv1.ResultBatch{Results: []*workerv1.Result{completed("t"), completed("t")}},
		&workerv1.Heartbeat{TaskId: "t"},
		&workerv1.Progress{TaskId: "t", Value: []byte("0.5")},
		&workerv1.Nack{TaskId: "t"},
		&workerv1.Defer{TaskId: "t"},
		&workerv1.Abandon{TaskId: "t"},
	}
}

// taskOf returns the task that an ack is for, and that of the first ack of a batch.
func taskOf(ev *workerv1.ServerEvent) string {
	acks := []interface{ GetTaskId() string }{ev.GetResultAck(), ev.GetHeartbeatAck(), ev.GetNackAck(), ev.GetDeferAck(), ev.GetAbandonAck(), ev.GetProgressAck()}
	for _, ack := range ev.GetResultAckBatch().GetAcks() {
		acks = append(acks, ack)
	}
	for _, ack := range acks {
		if id := ack.GetTaskId(); id != "" {
			return id
		}
	}
	return ""
}

func TestEveryMessageOfAWorkerIsInThisList(t *testing.T) {
	kinds := map[protoreflect.Name]bool{"Hello": true}
	for _, message := range everyMessage() {
		kinds[message.ProtoReflect().Descriptor().Name()] = true
	}
	events := (&workerv1.WorkerEvent{}).ProtoReflect().Descriptor().Fields()
	for i := range events.Len() {
		if name := events.Get(i).Message().Name(); !kinds[name] {
			t.Errorf("the tests of the refusals have no %s", name)
		}
	}
}

// TestARefusalHasTheCodeOfTheRESTAPI: whatever a worker sends, the answer to it says
// why it failed with the code and the wait that an HTTP request gets for the same
// failure, and an ack still names its task.
func TestARefusalHasTheCodeOfTheRESTAPI(t *testing.T) {
	var log strings.Builder
	logger := slog.New(slog.NewTextHandler(&log, nil))
	refuse := func(e *domain.Error) *workerv1.Refusal { return &workerv1.Refusal{Code: e.Code, Message: e.Message} }
	for _, tc := range []struct {
		err    error
		want   *workerv1.Refusal
		waits  time.Duration
		logged bool
	}{
		{err: domain.ErrTaskNotFound, want: refuse(domain.ErrTaskNotFound)},
		{err: domain.ErrTaskNotInProgress, want: refuse(domain.ErrTaskNotInProgress)},
		{err: domain.ErrNotLeaseOwner, want: refuse(domain.ErrNotLeaseOwner)},
		{err: domain.ErrInvalidRequest.Withf("'leaseSeconds' is too long"), want: refuse(domain.ErrInvalidRequest.Withf("'leaseSeconds' is too long"))},
		{err: fmt.Errorf("commit: %w", domain.ErrLeaderUnavailable), want: refuse(domain.ErrLeaderUnavailable), waits: time.Second},
		{err: fmt.Errorf("commit: %w", domain.ErrOutcomeUnknown), want: refuse(domain.ErrOutcomeUnknown), logged: true},
		{err: errors.New("pebble: disk on fire"), want: refuse(domain.ErrInternal), logged: true},
	} {
		if tc.waits > 0 {
			tc.want.RetryAfter = durationpb.New(tc.waits)
		}
		for _, message := range everyMessage() {
			log.Reset()
			backend := failingBackend{err: tc.err}
			srv, sess := &Server{Scheduler: backend, Results: backend, Logger: logger}, scopedSession(t)
			sess.grant = commandgrant.FromEventTypes([]string{"*"})
			answer := ask(t, srv, sess, message)
			refusals := refusalsIn(answer)
			if len(refusals) == 0 {
				t.Errorf("%T, %v: answered with %v, want a refusal", message, tc.err, answer)
			}
			for _, got := range refusals {
				if !proto.Equal(got, tc.want) {
					t.Errorf("%T, %v: refused with %v, want %v", message, tc.err, got, tc.want)
				}
			}
			if _, ready := message.(*workerv1.Ready); !ready && taskOf(answer) != "t" {
				t.Errorf("%T: the refusal %v does not name the task", message, answer)
			}
			if got := strings.Contains(log.String(), "codeq_request_failed"); got != tc.logged {
				t.Errorf("%T, %v: log %q; want the failure logged = %v", message, tc.err, log.String(), tc.logged)
			}
		}
	}
}

// TestAMessageWithoutItsScopeIsRefusedInItsAck: the server does nothing for a message
// that the token has no scope for, and the answer names the scope.
func TestAMessageWithoutItsScopeIsRefusedInItsAck(t *testing.T) {
	needs := map[protoreflect.Name]string{
		"Ready": auth.ScopeClaim, "Result": auth.ScopeResult, "ResultBatch": auth.ScopeResult, "Heartbeat": auth.ScopeHeartbeat,
		"Progress": auth.ScopeHeartbeat, "Nack": auth.ScopeNack, "Defer": auth.ScopeNack, "Abandon": auth.ScopeAbandon,
	}
	for _, message := range everyMessage() {
		scope := needs[message.ProtoReflect().Descriptor().Name()]
		sess := scopedSession(t)
		sess.grant = commandgrant.FromEventTypes([]string{"*"})
		sess.claims = &auth.Claims{Scopes: slices.DeleteFunc(slices.Clone(allScopes), func(s string) bool { return s == scope })}
		// A backend that nobody calls: a call would panic.
		answer := ask(t, &Server{}, sess, message)
		refusals := refusalsIn(answer)
		if len(refusals) == 0 {
			t.Errorf("%T without %s: answered with %v, want a refusal", message, scope, answer)
		}
		for _, got := range refusals {
			if want := "the token lacks the scope " + scope; got.GetCode() != domain.ErrForbidden.Code || got.GetMessage() != want {
				t.Errorf("%T without %s: refused with %v, want %s: %s", message, scope, got, domain.ErrForbidden.Code, want)
			}
		}
		if open := sess.openReadys.Load(); open != 0 {
			t.Errorf("%T without %s: %d open Readys", message, scope, open)
		}
	}
}

// TestResultBatchAnswersEveryItem: an item the stream refuses keeps its own
// code next to the others, and a service that answers for no item never
// becomes a success.
func TestResultBatchAnswersEveryItem(t *testing.T) {
	batch := &workerv1.ResultBatch{Results: []*workerv1.Result{
		completed("t-1"),
		nil,
		{TaskId: "t-3", Status: "DONE"},
		{TaskId: "t-4", Status: "COMPLETED", ResultJson: []byte(`[1`)},
	}}
	for name, tc := range map[string]struct {
		backend failingBackend
		first   string
	}{
		"stored":                           {failingBackend{}, ""},
		"no answers":                       {failingBackend{short: true}, "internal"},
		"no answers, the leadership moved": {failingBackend{short: true, err: domain.ErrLeaderUnavailable}, "leader_unavailable"},
	} {
		sess := scopedSession(t)
		srv := &Server{Results: tc.backend, Logger: slog.New(slog.DiscardHandler)}
		acks := ask(t, srv, sess, batch).GetResultAckBatch().GetAcks()
		if len(acks) != 4 {
			t.Fatalf("%s: %d acks, want 4", name, len(acks))
		}
		for i, want := range []string{tc.first, "invalid_request", "invalid_request", "invalid_request"} {
			if acks[i].GetRefusal().GetCode() != want || acks[i].Ok != (want == "") || acks[i].TaskId != batch.Results[i].GetTaskId() {
				t.Errorf("%s: ack %d is %+v, want the code %q", name, i, acks[i], want)
			}
		}
	}
}

// eventStream replays events, then io.EOF, and records what the server sends.
type eventStream struct {
	grpc.ServerStream
	ctx    context.Context
	events []*workerv1.WorkerEvent
	mu     sync.Mutex
	sent   []*workerv1.ServerEvent
}

func (f *eventStream) Context() context.Context { return f.ctx }

func (f *eventStream) Recv() (*workerv1.WorkerEvent, error) {
	if len(f.events) == 0 {
		return nil, io.EOF
	}
	ev := f.events[0]
	f.events = f.events[1:]
	return ev, nil
}

func (f *eventStream) Send(ev *workerv1.ServerEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, ev)
	return nil
}

// TestTheReadLoopRefusesWhatNobodyDoes: a message gets its refusal in the answer to
// it, and what has no answer of its own gets a ServerError. The stream goes on.
func TestTheReadLoopRefusesWhatNobodyDoes(t *testing.T) {
	hello := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "tok"}}}
	claims := &auth.Claims{Subject: "w", Scopes: []string{"codeq:claim"}, EventTypes: []string{"render"}, Raw: map[string]any{"tenantId": "local-tenant"}}
	srv := New(failingBackend{}, failingBackend{}, mapValidator{"tok": claims}, nil, 60)
	stream := &eventStream{ctx: context.Background(), events: []*workerv1.WorkerEvent{
		hello,
		hello,
		{},
		{Event: &workerv1.WorkerEvent_Nack{Nack: &workerv1.Nack{TaskId: "t"}}},
		{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{"export"}}}},
	}}
	if err := srv.Stream(stream); err != nil {
		t.Fatal(err)
	}
	noScope := domain.ErrForbidden.Withf("the token lacks the scope codeq:nack")
	serverError := func(e *domain.Error) *workerv1.ServerEvent {
		return &workerv1.ServerEvent{Event: &workerv1.ServerEvent_Error{Error: &workerv1.ServerError{Refusal: refusalOf(e)}}}
	}
	want := []*workerv1.ServerEvent{
		serverError(errAlreadyAuthenticated),
		serverError(errUnknownEvent),
		{Event: &workerv1.ServerEvent_NackAck{NackAck: &workerv1.NackAck{TaskId: "t", Refusal: refusalOf(noScope)}}},
		{Event: &workerv1.ServerEvent_ReadyRefused{ReadyRefused: &workerv1.ReadyRefused{Refusal: refusalOf(domain.ErrEventTypeNotAllowed)}}},
	}
	got := stream.sent[1:] // after the HelloAck
	if len(got) != len(want) {
		t.Fatalf("the server sent %v, want %v", got, want)
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Errorf("answer %d is %v, want %v", i, got[i], want[i])
		}
	}
}
