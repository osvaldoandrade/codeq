package workerclient

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// loop is the server's end of a worker stream without a connection and without a server:
// it answers each Ready of the worker with tasks, when the test says so, and takes every
// result. What it allocates itself is four objects for each message with results, so what a
// test counts is what the client allocates.
type loop struct {
	grpc.ClientStream
	ctx    context.Context
	events chan *workerv1.ServerEvent
	// closed is closed when the worker has closed its side, and the server ends the stream
	// then.
	closed chan struct{}
	// asked gets a value for each Ready, and told one for each task whose result has come.
	asked, told chan struct{}
	// tasks are what the server hands out, in turn: a task comes again when the worker
	// has asked for others after it, and so has nothing of it any more.
	tasks [2]*workerv1.ServerEvent
	turn  int
	size  int
	acks  map[string]*workerv1.ResultAck
}

// newLoop returns a server that hands out n tasks at a time.
func newLoop(n int) *loop {
	s := &loop{
		events: make(chan *workerv1.ServerEvent, 16), closed: make(chan struct{}),
		asked: make(chan struct{}, 16), told: make(chan struct{}, 4*n), size: n, acks: map[string]*workerv1.ResultAck{},
	}
	now := time.Now()
	for turn := range s.tasks {
		tasks := make([]*workerv1.Task, n)
		for i := range tasks {
			id := fmt.Sprintf("0199c0de-0000-7000-800%d-%012d", turn, i)
			tasks[i] = &workerv1.Task{
				Id: id, Command: "WORK", Payload: []byte(`{"bench":true}`), Attempts: 1, MaxAttempts: 5, TenantId: "tenant",
				CreatedAt: timestamppb.New(now), ClaimedAt: timestamppb.New(now), LeaseUntil: timestamppb.New(now.Add(5 * time.Minute)),
			}
			s.acks[id] = &workerv1.ResultAck{TaskId: id, Ok: true}
		}
		s.tasks[turn] = &workerv1.ServerEvent{Event: &workerv1.ServerEvent_TaskBatch{TaskBatch: &workerv1.TaskBatch{Tasks: tasks}}}
		if n == 1 {
			s.tasks[turn] = &workerv1.ServerEvent{Event: &workerv1.ServerEvent_Task{Task: &workerv1.TaskAssignment{Task: tasks[0]}}}
		}
	}
	return s
}

func (s *loop) open(ctx context.Context, _ *grpc.ClientConn) (grpc.BidiStreamingClient[workerv1.WorkerEvent, workerv1.ServerEvent], error) {
	s.ctx = ctx
	return s, nil
}

func (s *loop) Context() context.Context { return s.ctx }

func (s *loop) CloseSend() error {
	close(s.closed)
	return nil
}

func (s *loop) Send(event *workerv1.WorkerEvent) error {
	switch e := event.Event.(type) {
	case *workerv1.WorkerEvent_Hello:
		s.events <- &workerv1.ServerEvent{Event: &workerv1.ServerEvent_HelloAck{HelloAck: &workerv1.HelloAck{MaxMessageBytes: 1 << 20}}}
	case *workerv1.WorkerEvent_Ready:
		s.asked <- struct{}{}
	case *workerv1.WorkerEvent_Result:
		s.events <- &workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAck{ResultAck: s.acks[e.Result.TaskId]}}
		s.told <- struct{}{}
	case *workerv1.WorkerEvent_ResultBatch:
		acks := make([]*workerv1.ResultAck, len(e.ResultBatch.Results))
		for i, result := range e.ResultBatch.Results {
			acks[i] = s.acks[result.TaskId]
		}
		s.events <- &workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAckBatch{ResultAckBatch: &workerv1.ResultAckBatch{Acks: acks}}}
		for range acks {
			s.told <- struct{}{}
		}
	}
	return nil
}

func (s *loop) Recv() (*workerv1.ServerEvent, error) {
	select {
	case event := <-s.events:
		return event, nil
	case <-s.closed:
		return nil, io.EOF
	case <-s.ctx.Done():
		return nil, io.EOF
	}
}

// round hands the worker its tasks, and returns when it has told the server how all of
// them ended and has asked for the next ones.
func (s *loop) round() {
	s.events <- s.tasks[s.turn%len(s.tasks)]
	s.turn++
	for range s.size {
		<-s.told
	}
	<-s.asked
}

// work runs a worker of the loop with one place until the test is over, and returns once it
// has asked for its first tasks.
func (s *loop) work(tb testing.TB, h Handler, onSettled func(Task, error)) {
	tb.Helper()
	c, err := New(Config{
		Addr: "codeq.invalid:9091", Token: "secret", Insecure: true, BatchSize: s.size, LeaseSeconds: 300,
		Logger: slog.New(slog.DiscardHandler), OnSettled: onSettled,
	})
	if err != nil {
		tb.Fatal(err)
	}
	c.open = func(r *run) transport { return newOverStream(r, c.remote, s.open) }
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan error, 1)
	go func() { over <- c.Run(ctx, h) }()
	tb.Cleanup(func() {
		cancel()
		if err := <-over; err != nil {
			tb.Errorf("Run returned %v", err)
		}
		_ = c.Close()
	})
	<-s.asked
}

// The cost of a task for the process of a worker is, next to what its handler does, what
// the client allocates for it. These bounds have room for a quarter more than it does, and
// hold what was won against the 54 objects that a task once took, and the 41 of a task
// that was claimed with others. A worker with an OnSettled has a goroutine for the calls
// of each claim, which costs three objects more.
func TestWhatATaskCostsAWorker(t *testing.T) {
	result := map[string]any{"ok": true}
	handler := func(context.Context, Task) Result { return Completed(result) }
	for _, c := range []struct {
		tasks     int // of a claim
		onSettled func(Task, error)
		most      float64 // objects for each task
	}{{1, nil, 27}, {32, nil, 16}, {1, func(Task, error) {}, 30}} {
		s := newLoop(c.tasks)
		s.work(t, handler, c.onSettled)
		for range 20 {
			s.round()
		}
		got := testing.AllocsPerRun(200, s.round) / float64(c.tasks)
		t.Logf("a task of a claim of %d costs %.1f objects (with OnSettled: %v)", c.tasks, got, c.onSettled != nil)
		if got > c.most {
			t.Errorf("a task of a claim of %d costs %.1f objects, want %.0f at most (with OnSettled: %v)", c.tasks, got, c.most, c.onSettled != nil)
		}
	}
}

// BenchmarkATaskOfAWorker is for profiles: go test -run '^$' -bench ATaskOfAWorker -cpuprofile.
func BenchmarkATaskOfAWorker(b *testing.B) {
	result := map[string]any{"ok": true}
	for _, tasks := range []int{1, 32} {
		b.Run(strconv.Itoa(tasks), func(b *testing.B) {
			s := newLoop(tasks)
			s.work(b, func(context.Context, Task) Result { return Completed(result) }, nil)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N / tasks {
				s.round()
			}
		})
	}
}
