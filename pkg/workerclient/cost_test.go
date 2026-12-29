package workerclient

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// loop is the server's end of a worker stream without a connection and without a server:
// it answers each Ready of the worker with the same tasks, when the test says so, and takes
// every result. What it allocates itself is four objects for each message with results, so
// what a test counts is what the client allocates.
type loop struct {
	grpc.ClientStream
	ctx    context.Context
	events chan *workerv1.ServerEvent
	// closed is closed when the worker has closed its side, and the server ends the stream
	// then.
	closed chan struct{}
	// asked gets a value for each Ready, and settled one for each task of which the owner
	// of the client has heard. The server hands out a task again only after that.
	asked, settled chan struct{}
	tasks          *workerv1.ServerEvent
	acks           map[string]*workerv1.ResultAck
}

// newLoop returns a server that hands out n tasks at a time.
func newLoop(n int) *loop {
	s := &loop{
		events: make(chan *workerv1.ServerEvent, 16), closed: make(chan struct{}),
		asked: make(chan struct{}, 16), settled: make(chan struct{}, 4*n), acks: map[string]*workerv1.ResultAck{},
	}
	now := time.Now()
	tasks := make([]*workerv1.Task, n)
	for i := range tasks {
		id := fmt.Sprintf("0199c0de-0000-7000-8000-%012d", i)
		tasks[i] = &workerv1.Task{
			Id: id, Command: "WORK", Payload: []byte(`{"bench":true}`), Attempts: 1, MaxAttempts: 5, TenantId: "tenant",
			CreatedAt: timestamppb.New(now), ClaimedAt: timestamppb.New(now), LeaseUntil: timestamppb.New(now.Add(5 * time.Minute)),
		}
		s.acks[id] = &workerv1.ResultAck{TaskId: id, Ok: true}
	}
	s.tasks = &workerv1.ServerEvent{Event: &workerv1.ServerEvent_TaskBatch{TaskBatch: &workerv1.TaskBatch{Tasks: tasks}}}
	if n == 1 {
		s.tasks = &workerv1.ServerEvent{Event: &workerv1.ServerEvent_Task{Task: &workerv1.TaskAssignment{Task: tasks[0]}}}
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
	case *workerv1.WorkerEvent_ResultBatch:
		acks := make([]*workerv1.ResultAck, len(e.ResultBatch.Results))
		for i, result := range e.ResultBatch.Results {
			acks[i] = s.acks[result.TaskId]
		}
		s.events <- &workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAckBatch{ResultAckBatch: &workerv1.ResultAckBatch{Acks: acks}}}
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
	s.events <- s.tasks
	for range s.acks {
		<-s.settled
	}
	<-s.asked
}

// work runs a worker of the loop with one place until the test is over, and returns once it
// has asked for its first tasks.
func (s *loop) work(t testing.TB, h Handler) {
	t.Helper()
	c, err := New(Config{
		Addr: "codeq.invalid:9091", Token: "secret", Insecure: true, BatchSize: len(s.acks), LeaseSeconds: 300,
		Logger: slog.New(slog.DiscardHandler), OnSettled: func(Task, error) { s.settled <- struct{}{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	c.open = func(r *run) transport { return newOverStream(r, c.remote, s.open) }
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan error, 1)
	go func() { over <- c.Run(ctx, h) }()
	t.Cleanup(func() {
		cancel()
		if err := <-over; err != nil {
			t.Errorf("Run returned %v", err)
		}
		_ = c.Close()
	})
	<-s.asked
}

// The cost of a task for the process of a worker is, next to what its handler does, what
// the client allocates for it. These bounds have room for a quarter more than it does, and
// hold what was won against the 54 objects that a task once took, and the 41 of a task
// that was claimed with others.
func TestWhatATaskCostsAWorker(t *testing.T) {
	result := map[string]any{"ok": true}
	handler := func(context.Context, Task) Result { return Completed(result) }
	for _, c := range []struct {
		tasks int     // of a claim
		most  float64 // objects for each task
	}{{1, 27}, {32, 16}} {
		s := newLoop(c.tasks)
		s.work(t, handler)
		for range 20 {
			s.round()
		}
		perRound := testing.AllocsPerRun(200, s.round)
		t.Logf("a task of a claim of %d costs %.1f objects", c.tasks, perRound/float64(c.tasks))
		if got := perRound / float64(c.tasks); got > c.most {
			t.Errorf("a task of a claim of %d costs %.1f objects, want %.0f at most", c.tasks, got, c.most)
		}
	}
}

// BenchmarkATaskOfAWorker is for profiles: go test -run '^$' -bench ATaskOfAWorker -cpuprofile.
func BenchmarkATaskOfAWorker(b *testing.B) {
	result := map[string]any{"ok": true}
	for _, tasks := range []int{1, 32} {
		b.Run(fmt.Sprint(tasks), func(b *testing.B) {
			s := newLoop(tasks)
			s.work(b, func(context.Context, Task) Result { return Completed(result) })
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N / tasks {
				s.round()
			}
		})
	}
}
