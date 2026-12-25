package worker

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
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
		backend, rates := &recordingBackend{}, claimRate(t, 2)
		scheduler := &awaitScheduler{
			Scheduler: backend,
			one:       func(_, _ context.Context) (*domain.Task, error) { return &domain.Task{ID: "one"}, nil },
			many: func(_, _ context.Context, _ int) ([]*domain.Task, error) {
				return []*domain.Task{{ID: "first"}, {ID: "second"}}, nil
			},
		}
		configure := func(srv *Server) {
			srv.RateLimits, srv.Results, srv.Limits = rates, backend, limits.Limits{MaxClaimBatch: 5}
		}
		stream, _, ended := openReadyStream(t, scheduler, configure)
		other, hangUp, otherEnded := openReadyStream(t, scheduler, configure)

		stream.ready(5)
		if got := stream.next(t).GetTaskBatch().GetTasks(); len(got) != 2 {
			t.Fatalf("the first Ready got %v", got)
		}
		other.ready(1)
		if got := other.next(t).GetTask().GetTask().GetId(); got != "one" {
			t.Fatalf("the second Ready got %q", got)
		}

		waiting := []*readyStream{stream, other, other, stream}
		for _, s := range waiting {
			s.ready(1)
			synctest.Wait() // it has its place in the line
		}
		stream.in <- &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Heartbeat{Heartbeat: &workerpb.Heartbeat{TaskId: "first"}}}
		if ack := stream.next(t).GetHeartbeatAck(); ack.GetTaskId() != "first" {
			t.Fatalf("a heartbeat while Readys wait: %v", ack)
		}
		stream.in <- &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Result{Result: completed("first")}}
		if ack := stream.next(t).GetResultAck(); ack.GetTaskId() != "first" {
			t.Fatalf("a result while Readys wait: %v", ack)
		}
		stream.ready(6)
		if e := stream.next(t).GetError(); e.GetCode() != domain.ErrInvalidRequest.Code {
			t.Fatalf("a Ready for too many tasks: %v", e)
		}
		after(0, "the last answer that needs no token")

		for i, s := range waiting {
			if got := s.next(t); got.GetTask() == nil {
				t.Fatalf("Ready %d of the line got %v, want its task", i+1, got)
			}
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
