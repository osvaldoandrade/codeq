package worker

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/crew"
	"github.com/osvaldoandrade/codeq/internal/testutil/goroutines"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// A stream works on crew.PerStream messages at a time, next to its open Readys.
// These tests have more than that on the way.

// quickBackend answers every message at once and counts the tasks. With a gate it
// holds each result until the gate is open.
type quickBackend struct {
	Scheduler
	gate                      chan struct{}
	claimed, released, stored atomic.Int64
	storing, most             atomic.Int64
}

func (b *quickBackend) AwaitTask(context.Context, context.Context, string, []domain.Command, int, string) (*domain.Task, error) {
	b.claimed.Add(1)
	return &domain.Task{ID: "t"}, nil
}

func (b *quickBackend) ReleaseClaims(_ context.Context, claimed []*domain.Task) {
	b.released.Add(int64(len(claimed)))
}

func (b *quickBackend) Heartbeat(context.Context, string, string, string, int) (coretask.Extended, error) {
	return coretask.Extended{}, nil
}

func (b *quickBackend) Submit(ctx context.Context, _ string, _ domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	now := b.storing.Add(1)
	defer b.storing.Add(-1)
	for most := b.most.Load(); now > most && !b.most.CompareAndSwap(most, now); most = b.most.Load() {
	}
	if b.gate != nil {
		select {
		case <-b.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	b.stored.Add(1)
	return &domain.ResultRecord{}, nil
}

func (b *quickBackend) BatchSubmit(context.Context, []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	return nil, nil
}

func boundedServer(backend *quickBackend) *Server {
	srv := readyServer(backend)
	srv.Results, srv.Limits = backend, limits.Limits{MaxReadyPerStream: crew.PerStream}
	return srv
}

var (
	aReady     = &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{"render"}}}}
	aHeartbeat = &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: "t"}}}
	aResult    = &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: completed("t")}}
)

// sendAll sends ev so many times, unless the stream ends first.
func (s *readyStream) sendAll(ev *workerv1.WorkerEvent, times int) {
	for range times {
		select {
		case s.in <- ev:
		case <-s.ctx.Done():
			return
		}
	}
}

// TestTheServerReadsAsFarAsTheWorkerReadsItsAnswers: when nobody takes the
// answers, the server stops reading, and the stream has no more goroutines than
// it may have. Nothing is lost by that. All messages are answered once the worker
// reads again.
func TestTheServerReadsAsFarAsTheWorkerReadsItsAnswers(t *testing.T) {
	const messages = 4 * crew.PerStream
	for name, tc := range map[string]struct {
		message  *workerv1.WorkerEvent
		answered func(*workerv1.ServerEvent) bool
	}{
		"heartbeats": {aHeartbeat, func(ev *workerv1.ServerEvent) bool { return ev.GetHeartbeatAck().GetOk() }},
		"results":    {aResult, func(ev *workerv1.ServerEvent) bool { return ev.GetResultAck().GetOk() }},
		"Readys":     {aReady, func(ev *workerv1.ServerEvent) bool { return ev.GetTask() != nil }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream, _, ended := openReadyStream(t, boundedServer(&quickBackend{}))
				synctest.Wait()
				before := goroutines.Count()
				go func() {
					stream.sendAll(tc.message, messages)
					close(stream.in)
				}()
				synctest.Wait()
				// The count is that of the whole process, so it has some room.
				if more := goroutines.Count() - before; more > crew.PerStream+50 {
					t.Fatalf("%d goroutines for a stream that nobody reads, want about %d", more, crew.PerStream)
				}
				for i := range messages {
					if ev := stream.next(t); !tc.answered(ev) {
						t.Fatalf("answer %d is %v", i, ev)
					}
				}
				requireEnded(t, ended, nil)
			})
		})
	}
}

// TestAResultDoesNotWaitForReadys: a worker may have all its Readys open and
// report on the tasks it has.
func TestAResultDoesNotWaitForReadys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &quickBackend{}
		srv := boundedServer(backend)
		srv.Scheduler = &awaitScheduler{Scheduler: backend, one: func(_, wait context.Context) (*domain.Task, error) {
			<-wait.Done()
			return nil, nil
		}}
		stream, _, ended := openReadyStream(t, srv)
		for range crew.PerStream {
			stream.in <- aReady
		}
		synctest.Wait()
		stream.in <- aResult
		if ack := stream.next(t).GetResultAck(); !ack.GetOk() {
			t.Fatalf("a result next to %d Readys got %v", crew.PerStream, ack)
		}
		stream.in <- aHeartbeat
		if ack := stream.next(t).GetHeartbeatAck(); !ack.GetOk() {
			t.Fatalf("a heartbeat next to %d Readys got %v", crew.PerStream, ack)
		}
		stream.in <- aReady
		stream.refused(t)
		close(stream.in)
		requireEnded(t, ended, nil)
	})
}

// TestAWorkerThatGoesAwayLeavesNothingBehind: the stream ends while all its
// goroutines are busy and a message waits for one of them. The tasks that have
// not reached the worker go back. A goroutine that is left fails the test at the
// end of its bubble.
func TestAWorkerThatGoesAwayLeavesNothingBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &quickBackend{}
		stream, hangUp, ended := openReadyStream(t, boundedServer(backend))
		go stream.sendAll(aReady, 4*crew.PerStream)
		synctest.Wait()
		hangUp()
		requireEnded(t, ended, context.Canceled)
		claimed, delivered := backend.claimed.Load(), int64(len(stream.sent))
		if released := backend.released.Load(); released != claimed-delivered || claimed < crew.PerStream {
			t.Errorf("%d tasks were claimed and %d delivered, but %d went back", claimed, delivered, released)
		}
	})
}

// TestAWorkerClientWithMoreSlotsThanTheServerTakes: our client reads while it
// sends, so it never has to wait for a server that waits for it. Its slots have
// three times as many results on the way as the server works on.
func TestAWorkerClientWithMoreSlotsThanTheServerTakes(t *testing.T) {
	const slots = 3 * crew.PerStream
	backend := &quickBackend{gate: make(chan struct{})}
	srv := boundedServer(backend)
	srv.Limits.MaxReadyPerStream = slots
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcServer := grpc.NewServer()
	srv.Register(grpcServer)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)
	client, err := workerclient.New(workerclient.Config{Addr: listener.Addr().String(), Token: readyToken, Commands: []string{"render"}, Concurrency: slots})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ended := make(chan error, 1)
	go func() {
		ended <- client.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result { return workerclient.Completed(nil) })
	}()
	wait.Until(t, wait.DefaultTimeout, "as many results in work as the server takes", func() bool {
		select {
		case err := <-ended:
			t.Fatalf("Run ended before that: %v", err) // at once when it cannot connect
		default:
		}
		return backend.storing.Load() == crew.PerStream
	})
	close(backend.gate)
	wait.Until(t, 6*wait.DefaultTimeout, "several results of each slot", func() bool { return backend.stored.Load() >= 5*slots })
	stop()
	requireEnded(t, ended, context.Canceled)
	if most := backend.most.Load(); most != crew.PerStream {
		t.Errorf("the server worked on %d results at a time, want %d", most, crew.PerStream)
	}
}
