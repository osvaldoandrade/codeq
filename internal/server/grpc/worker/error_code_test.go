package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"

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

// refusals sends one event of every kind to a backend that fails with err and
// returns the code and the text of each answer.
func refusals(t *testing.T, backend failingBackend, logger *slog.Logger) map[string][2]string {
	t.Helper()
	srv := &Server{Scheduler: backend, Results: backend, Logger: logger}
	ctx := context.Background()
	out := map[string][2]string{}

	sess := scopedSession(t)
	sess.grant = commandgrant.FromEventTypes([]string{"*"})
	srv.handleHeartbeat(ctx, sess, &workerv1.Heartbeat{TaskId: "t"})
	heartbeat := sent(t, sess).GetHeartbeatAck()
	out["heartbeat"] = [2]string{heartbeat.GetCode(), heartbeat.GetErrorMessage()}
	srv.handleAbandon(ctx, sess, &workerv1.Abandon{TaskId: "t"})
	abandon := sent(t, sess).GetAbandonAck()
	out["abandon"] = [2]string{abandon.GetCode(), abandon.GetErrorMessage()}
	srv.handleNack(ctx, sess, &workerv1.Nack{TaskId: "t"})
	nack := sent(t, sess).GetNackAck()
	out["nack"] = [2]string{nack.GetCode(), nack.GetErrorMessage()}
	srv.handleDefer(ctx, sess, &workerv1.Defer{TaskId: "t"})
	deferred := sent(t, sess).GetDeferAck()
	out["defer"] = [2]string{deferred.GetCode(), deferred.GetErrorMessage()}
	srv.handleResult(ctx, sess, completed("t"))
	result := sent(t, sess).GetResultAck()
	out["result"] = [2]string{result.GetCode(), result.GetErrorMessage()}
	srv.handleResultBatch(ctx, sess, &workerv1.ResultBatch{Results: []*workerv1.Result{completed("t")}})
	batch := sent(t, sess).GetResultAckBatch().GetAcks()
	out["result batch"] = [2]string{batch[0].GetCode(), batch[0].GetErrorMessage()}

	for name, count := range map[string]int32{"ready": 1, "ready batch": 5} {
		srv.handleReady(ctx, ctx, sess, &workerv1.Ready{Commands: []string{"render"}, Count: count})
		failed := sent(t, sess).GetError()
		out[name] = [2]string{failed.GetCode(), failed.GetCode() + ": " + failed.GetMessage()}
	}
	return out
}

// TestWorkerAnswersCarryTheCodeOfTheRESTAPI: every ack, and the error of a
// Ready, has the code an HTTP request gets for the same failure.
func TestWorkerAnswersCarryTheCodeOfTheRESTAPI(t *testing.T) {
	var log strings.Builder
	logger := slog.New(slog.NewTextHandler(&log, nil))
	for _, tc := range []struct {
		err    error
		want   *domain.Error
		logged bool
	}{
		{domain.ErrTaskNotFound, domain.ErrTaskNotFound, false},
		{domain.ErrTaskNotInProgress, domain.ErrTaskNotInProgress, false},
		{domain.ErrNotLeaseOwner, domain.ErrNotLeaseOwner, false},
		{domain.ErrInvalidRequest.Withf("'leaseSeconds' is too long"), domain.ErrInvalidRequest.Withf("'leaseSeconds' is too long"), false},
		{fmt.Errorf("commit: %w", domain.ErrLeaderUnavailable), domain.ErrLeaderUnavailable, false},
		{fmt.Errorf("commit: %w", domain.ErrOutcomeUnknown), domain.ErrOutcomeUnknown, true},
		{errors.New("pebble: disk on fire"), domain.ErrInternal, true},
	} {
		log.Reset()
		for op, got := range refusals(t, failingBackend{err: tc.err}, logger) {
			if got != [2]string{tc.want.Code, tc.want.Code + ": " + tc.want.Message} {
				t.Errorf("%s, %v: answered %q; want %v", op, tc.err, got, tc.want)
			}
		}
		if got := strings.Contains(log.String(), "codeq_request_failed"); got != tc.logged {
			t.Errorf("%v: log %q; want the failure logged = %v", tc.err, log.String(), tc.logged)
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
		srv.handleResultBatch(context.Background(), sess, batch)
		acks := sent(t, sess).GetResultAckBatch().GetAcks()
		if len(acks) != 4 {
			t.Fatalf("%s: %d acks, want 4", name, len(acks))
		}
		for i, want := range []string{tc.first, "invalid_request", "invalid_request", "invalid_request"} {
			if acks[i].Code != want || acks[i].Ok != (want == "") || acks[i].TaskId != batch.Results[i].GetTaskId() {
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

// TestServerErrorsOfTheWorkerStreamCarryACode: the failures that belong to no
// ack, through the read loop of the stream.
func TestServerErrorsOfTheWorkerStreamCarryACode(t *testing.T) {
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
	var got []string
	for _, ev := range stream.sent {
		if e := ev.GetError(); e != nil {
			got = append(got, e.Code+": "+e.Message)
		}
	}
	want := []string{errAlreadyAuthenticated.Error(), errUnknownEvent.Error(), "forbidden: the token lacks the scope codeq:nack", domain.ErrEventTypeNotAllowed.Error()}
	if len(got) != len(want) {
		t.Fatalf("server errors %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("server error %d: %q, want %q", i, got[i], want[i])
		}
	}
}
