package worker

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// claimRate returns the rates of an API that lets a tenant claim burst times at
// once, and once a second after that. The time is that of the synctest bubble
// of t.
func claimRate(t *testing.T, burst int) *ratelimit.API {
	t.Helper()
	limiter := ratelimit.NewInMemoryLimiter()
	t.Cleanup(func() { _ = limiter.Close() })
	return ratelimit.NewAPI(limiter, ratelimit.Bucket{}, ratelimit.Bucket{RequestsPerMinute: 60, BurstSize: burst}, ratelimit.Bucket{})
}

// oneTask is a queue that always has a task.
func oneTask(_, _ context.Context) (*domain.Task, error) { return &domain.Task{ID: "one"}, nil }

// assigned waits for the answer to a Ready, which has to be a task.
func (s *readyStream) assigned(t *testing.T) {
	t.Helper()
	if ev := s.next(t); ev.GetTask().GetTask().GetId() == "" {
		t.Fatalf("a Ready got %v, want a task", ev)
	}
}

// refused waits for the answer to a Ready that the stream has no room for.
func (s *readyStream) refused(t *testing.T) {
	t.Helper()
	ev := s.next(t)
	if e := ev.GetError(); e.GetCode() != domain.ErrRateLimited.Code || !strings.Contains(e.GetMessage(), "limits.maxReadyPerStream") {
		t.Fatalf("got %v, want %s naming limits.maxReadyPerStream", ev, domain.ErrRateLimited.Code)
	}
}

// TestAReadyOverTheRateWaitsForItsToken: a Ready takes one token, whatever its
// count, and the streams of a tenant share them. A worker does not send a Ready
// again, so one that finds no token is never refused. It gets its task when its
// turn comes. What a worker reports meanwhile is answered at once, and so is a
// Ready that asks for too much.
func TestAReadyOverTheRateWaitsForItsToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		after := func(want time.Duration, what string) {
			t.Helper()
			if since := time.Since(start); since != want {
				t.Fatalf("%s after %s, want %s", what, since, want)
			}
		}
		backend := &recordingBackend{}
		srv := readyServer(&awaitScheduler{
			Scheduler: backend,
			one:       oneTask,
			many: func(_, _ context.Context, _ int) ([]*domain.Task, error) {
				return []*domain.Task{{ID: "first"}, {ID: "second"}}, nil
			},
		})
		srv.Results, srv.RateLimits, srv.Limits = backend, claimRate(t, 2), limits.Limits{MaxClaimBatch: 5}
		stream, _, ended := openReadyStream(t, srv)
		other, hangUp, otherEnded := openReadyStream(t, srv)

		stream.ready(5)
		if got := stream.next(t).GetTaskBatch().GetTasks(); len(got) != 2 {
			t.Fatalf("the first Ready got %v", got)
		}
		other.ready(1)
		other.assigned(t)

		waiting := []*readyStream{stream, other, other, stream}
		for _, s := range waiting {
			s.ready(1)
			synctest.Wait() // it has its place in the line
		}
		stream.in <- &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: "first"}}}
		if ack := stream.next(t).GetHeartbeatAck(); ack.GetTaskId() != "first" {
			t.Fatalf("a heartbeat while Readys wait: %v", ack)
		}
		stream.in <- &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: completed("first")}}
		if ack := stream.next(t).GetResultAck(); ack.GetTaskId() != "first" {
			t.Fatalf("a result while Readys wait: %v", ack)
		}
		stream.ready(6)
		if e := stream.next(t).GetError(); e.GetCode() != domain.ErrInvalidRequest.Code {
			t.Fatalf("a Ready for too many tasks: %v", e)
		}
		after(0, "the last answer that needs no token")

		for i, s := range waiting {
			s.assigned(t)
			after(time.Duration(i+1)*time.Second, "a task")
		}

		stream.ready(1)
		other.ready(1)
		synctest.Wait()
		close(stream.in)
		requireEnded(t, ended, nil)
		hangUp()
		requireEnded(t, otherEnded, context.Canceled)
		after(4*time.Second, "the end of both streams")
		if n := len(stream.sent) + len(other.sent); n != 0 {
			t.Fatalf("%d events for Readys that ended with their stream", n)
		}
	})
}

// TestAStreamHoldsSoManyReadysOpen: a Ready is open until it has its answer. One
// beyond limits.maxReadyPerStream is refused, and each answer makes room for
// another. A second stream has room of its own.
func TestAStreamHoldsSoManyReadysOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tasks := make(chan *domain.Task)
		srv := readyServer(&awaitScheduler{one: func(_, wait context.Context) (*domain.Task, error) {
			select {
			case task := <-tasks:
				return task, nil
			case <-wait.Done():
				return nil, nil
			}
		}})
		srv.Limits = limits.Limits{MaxReadyPerStream: 2}
		stream, _, ended := openReadyStream(t, srv)
		other, _, _ := openReadyStream(t, srv)

		stream.ready(1)
		stream.ready(1)
		for range 3 {
			stream.ready(1)
			stream.refused(t)
		}
		other.ready(1)
		for range 3 {
			tasks <- &domain.Task{ID: "one"}
		}
		stream.assigned(t)
		stream.assigned(t)
		other.assigned(t)

		stream.ready(1)
		tasks <- &domain.Task{ID: "one"}
		stream.assigned(t)
		close(stream.in)
		requireEnded(t, ended, nil)
	})
}

// TestAReadyThatWaitsForItsTokenIsOpen: so limits.maxReadyPerStream also bounds
// what the server holds for a tenant over its rate.
func TestAReadyThatWaitsForItsTokenIsOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := readyServer(&awaitScheduler{one: oneTask})
		srv.RateLimits, srv.Limits = claimRate(t, 1), limits.Limits{MaxReadyPerStream: 2}
		stream, _, _ := openReadyStream(t, srv)
		stream.ready(1)
		stream.assigned(t) // with the only token of the burst
		stream.ready(1)
		stream.ready(1)
		stream.ready(1)
		stream.refused(t)
		stream.assigned(t) // a second later
		stream.ready(1)
		stream.assigned(t)
		stream.assigned(t)
	})
}

// TestAReadyIsClosedBeforeItsAnswerLeaves: otherwise a worker that is quicker
// than the server is refused although it is within the limit.
func TestAReadyIsClosedBeforeItsAnswerLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, sess := &Server{Scheduler: &awaitScheduler{one: oneTask}}, scopedSession(t)
		sess.grant = commandgrant.FromEventTypes([]string{"*"})
		sess.sendCh = make(chan *workerv1.ServerEvent) // the answer waits here for the test
		if !srv.admitReady(sess) || sess.openReadys.Load() != 1 {
			t.Fatalf("%d open Readys after one was admitted", sess.openReadys.Load())
		}
		go srv.handleReady(t.Context(), t.Context(), sess, &workerv1.Ready{Commands: []string{"render"}})
		synctest.Wait()
		if open := sess.openReadys.Load(); open != 0 {
			t.Fatalf("%d open Readys while the answer is on its way", open)
		}
		if answer := <-sess.sendCh; answer.GetTask() == nil {
			t.Fatalf("answered with %v", answer)
		}
	})
}
