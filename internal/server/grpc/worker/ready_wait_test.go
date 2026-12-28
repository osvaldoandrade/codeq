package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	readyToken   = "ready-token"
	readyTimeout = 10 * time.Second
)

// readyStream is the server's end of a worker stream the test drives.
type readyStream struct {
	grpc.ServerStream
	ctx  context.Context
	in   chan *workerv1.WorkerEvent // closed when the worker closes its side
	sent chan *workerv1.ServerEvent
}

func (s *readyStream) Context() context.Context { return s.ctx }

func (s *readyStream) Send(ev *workerv1.ServerEvent) error {
	select {
	case s.sent <- ev:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *readyStream) Recv() (*workerv1.WorkerEvent, error) {
	select {
	case ev, open := <-s.in:
		if !open {
			return nil, io.EOF
		}
		return ev, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// awaitScheduler answers the two waiting claims with the test's functions.
type awaitScheduler struct {
	Scheduler
	one  func(ctx, wait context.Context) (*domain.Task, error)
	many func(ctx, wait context.Context, max int) ([]*domain.Task, error)
}

func (s *awaitScheduler) AwaitTask(ctx, wait context.Context, _ string, _ []domain.Command, _ int, _ string) (*domain.Task, error) {
	return s.one(ctx, wait)
}

func (s *awaitScheduler) AwaitManyTasks(ctx, wait context.Context, _ string, _ []domain.Command, _ int, max int, _ string) ([]*domain.Task, error) {
	return s.many(ctx, wait, max)
}

// readyServer is a server that knows the token of openReadyStream.
func readyServer(scheduler Scheduler) *Server {
	return New(scheduler, nil, mapValidator{readyToken: &auth.Claims{
		Subject: "w", EventTypes: []string{"*"}, Scopes: []string{"codeq:claim", "codeq:result", "codeq:heartbeat"}, Raw: map[string]any{"tenantId": "tenant-a"},
	}}, nil, 60)
}

// openReadyStream runs Stream for an authenticated worker. ended receives what
// Stream returned.
func openReadyStream(t *testing.T, srv *Server) (stream *readyStream, hangUp context.CancelFunc, ended <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream = &readyStream{ctx: ctx, in: make(chan *workerv1.WorkerEvent, 8), sent: make(chan *workerv1.ServerEvent, 8)}
	done := make(chan error, 1)
	go func() { done <- srv.Stream(stream) }()
	stream.in <- &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: readyToken}}}
	if ack := stream.next(t).GetHelloAck(); ack == nil {
		t.Fatal("no HelloAck")
	}
	return stream, cancel, done
}

func (s *readyStream) ready(count int32) {
	s.in <- &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{"render"}, Count: count}}}
}

func (s *readyStream) next(t *testing.T) *workerv1.ServerEvent {
	t.Helper()
	select {
	case ev := <-s.sent:
		return ev
	case <-time.After(readyTimeout):
		t.Fatal("the server sent nothing")
		return nil
	}
}

func requireEnded(t *testing.T, ended <-chan error, want error) {
	t.Helper()
	select {
	case err := <-ended:
		if !errors.Is(err, want) {
			t.Fatalf("Stream returned %v, want %v", err, want)
		}
	case <-time.After(readyTimeout):
		t.Fatal("Stream did not return")
	}
}

func TestReadyIsAnsweredWithWhatTheClaimReturned(t *testing.T) {
	t.Parallel()
	stream, _, _ := openReadyStream(t, readyServer(&awaitScheduler{
		one: func(_, _ context.Context) (*domain.Task, error) { return &domain.Task{ID: "single"}, nil },
		many: func(_, _ context.Context, max int) ([]*domain.Task, error) {
			if max != 3 {
				t.Errorf("batch of %d, want 3", max)
			}
			return []*domain.Task{{ID: "first"}, {ID: "second"}}, nil
		},
	}))
	stream.ready(0)
	if got := stream.next(t).GetTask().GetTask().GetId(); got != "single" {
		t.Fatalf("assigned %q", got)
	}
	stream.ready(3)
	batch := stream.next(t).GetTaskBatch().GetTasks()
	if len(batch) != 2 || batch[0].Id != "first" || batch[1].Id != "second" {
		t.Fatalf("batch %v", batch)
	}
}

// A claim that fails is answered, so the slot behind the Ready does not wait
// for a task that will not come. A node that is no longer the leader is the
// usual reason.
func TestAFailedClaimIsAnswered(t *testing.T) {
	t.Parallel()
	lost, want := fmt.Errorf("claim: %w", domain.ErrLeaderUnavailable), domain.ErrLeaderUnavailable
	stream, _, _ := openReadyStream(t, readyServer(&awaitScheduler{
		one:  func(_, _ context.Context) (*domain.Task, error) { return nil, lost },
		many: func(_, _ context.Context, _ int) ([]*domain.Task, error) { return nil, lost },
	}))
	for _, count := range []int32{1, 2} {
		stream.ready(count)
		if got := stream.next(t).GetReadyRefused().GetRefusal(); got.GetCode() != want.Code || got.GetMessage() != want.Message {
			t.Fatalf("count %d: event %v, want %v", count, got, want)
		}
	}
}

// Nobody reads the answer of a stream that has ended, but a claim that failed
// because of the server is still in the log.
func TestFailedClaimOfAnEndedStreamIsOnlyLogged(t *testing.T) {
	t.Parallel()
	var log strings.Builder
	ended, end := context.WithCancel(context.Background())
	end()
	for name, tc := range map[string]struct {
		err    error
		logged bool
	}{
		"the claim failed":      {errors.New("pebble: disk on fire"), true},
		"the stream ended it":   {ended.Err(), false},
		"it only found no task": {nil, false},
	} {
		log.Reset()
		srv := &Server{Scheduler: failingBackend{err: tc.err}, Logger: slog.New(slog.NewTextHandler(&log, nil))}
		sess := scopedSession(t)
		sess.grant = commandgrant.FromEventTypes([]string{"*"})
		handle(ended, t, srv, sess, &workerv1.Ready{Commands: []string{"render"}})
		if n := len(sess.sendCh); n != 0 {
			t.Errorf("%s: %d events for a stream that has ended", name, n)
		}
		if got := strings.Contains(log.String(), "codeq_request_failed"); got != tc.logged {
			t.Errorf("%s: log %q, want the failure logged = %v", name, log.String(), tc.logged)
		}
	}
}

// A Ready is held for as long as the worker can use its task. A worker that
// closed its side of the stream cannot report a result any more, so its Readys
// end and the stream with them. The claims are not canceled: one that is
// taking a task finishes, and its task is sent.
func TestWaitingReadysEndWhenTheWorkerClosesItsSide(t *testing.T) {
	t.Parallel()
	waiting := make(chan struct{}, 2)
	stream, _, ended := openReadyStream(t, readyServer(&awaitScheduler{
		one: func(ctx, wait context.Context) (*domain.Task, error) {
			waiting <- struct{}{}
			<-wait.Done()
			if ctx.Err() != nil {
				t.Error("the end of the wait canceled the claim")
			}
			return &domain.Task{ID: "taken-last"}, nil
		},
		many: func(_, wait context.Context, _ int) ([]*domain.Task, error) {
			waiting <- struct{}{}
			<-wait.Done()
			return nil, nil
		},
	}))
	stream.ready(1)
	stream.ready(2)
	<-waiting
	<-waiting
	close(stream.in)
	requireEnded(t, ended, nil)
	if got := stream.next(t).GetTask().GetTask().GetId(); got != "taken-last" {
		t.Fatalf("assigned %q", got)
	}
	if n := len(stream.sent); n != 0 {
		t.Fatalf("%d more events for a Ready that got nothing", n)
	}
}

func TestWaitingReadysEndWithTheStream(t *testing.T) {
	t.Parallel()
	waiting := make(chan struct{}, 1)
	stream, hangUp, ended := openReadyStream(t, readyServer(&awaitScheduler{
		one: func(ctx, wait context.Context) (*domain.Task, error) {
			waiting <- struct{}{}
			<-wait.Done()
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}))
	stream.ready(1)
	<-waiting
	hangUp()
	requireEnded(t, ended, context.Canceled)
	if n := len(stream.sent); n != 0 {
		t.Fatalf("%d events for a worker that is gone", n)
	}
}
