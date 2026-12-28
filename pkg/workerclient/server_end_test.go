package workerclient

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// serverEnd is the server's end of the stream of one worker: a test sees what the
// worker sends, and answers it. It counts the Readys that wait for an answer, and
// fails the test when there are more of them than slots.
//
// The tests with it run in a synctest bubble. Its clock moves on only when nobody
// has anything left to do, so a pause has its exact length and an hour passes at
// once.
type serverEnd struct {
	grpc.ClientStream // the client calls none of its other methods

	t       *testing.T
	ctx     context.Context
	stop    context.CancelFunc // ends the context of the worker
	sent    chan *workerpb.WorkerEvent
	answers chan *workerpb.ServerEvent // closed when the server ends the stream
	failure error                      // why it ends it, nil for no reason
	closed  chan struct{}              // closed when the worker closes its side
	ended   chan error                 // what the worker returned

	slots, open int
}

func (s *serverEnd) Send(ev *workerpb.WorkerEvent) error {
	select {
	case s.sent <- ev:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *serverEnd) Recv() (*workerpb.ServerEvent, error) {
	select {
	case ev, open := <-s.answers:
		if !open {
			return nil, cmp.Or(s.failure, io.EOF)
		}
		return ev, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *serverEnd) CloseSend() error {
	close(s.closed)
	return nil
}

// inFull stands in for the random part of a pause and cuts nothing off.
func inFull(time.Duration) time.Duration { return 0 }

// startWorker runs a worker on a stream to the server it returns. With draw nil the
// pauses of its slots are as random as they are in a program.
func startWorker(t *testing.T, cfg Config, draw func(time.Duration) time.Duration, h Handler) *serverEnd {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	cfg.defaults()
	ctx, stop := context.WithCancel(context.Background())
	server := &serverEnd{
		t: t, ctx: ctx, stop: stop, slots: cfg.Concurrency,
		sent: make(chan *workerpb.WorkerEvent, 256), answers: make(chan *workerpb.ServerEvent, 256),
		closed: make(chan struct{}), ended: make(chan error, 1),
	}
	worker := newSession(ctx, cfg, server)
	if draw != nil {
		worker.draw = draw
	}
	go func() {
		err := worker.run(ctx, h)
		worker.closeWriter()
		server.ended <- err
	}()
	t.Cleanup(stop)
	server.answers <- &workerpb.ServerEvent{Event: &workerpb.ServerEvent_HelloAck{HelloAck: &workerpb.HelloAck{}}}
	if ev := server.next(); ev.GetHello() == nil {
		t.Fatalf("the worker began with %v", ev)
	}
	return server
}

// take counts what the worker has sent if it is a Ready, and reports whether it is.
func (s *serverEnd) take(ev *workerpb.WorkerEvent) bool {
	s.t.Helper()
	if ev.GetReady() == nil {
		return false
	}
	s.open++
	if s.open > s.slots {
		s.t.Fatalf("the server holds %d Readys of a worker with %d slots", s.open, s.slots)
	}
	return true
}

// next returns the next message of the worker.
func (s *serverEnd) next() *workerpb.WorkerEvent {
	s.t.Helper()
	select {
	case ev := <-s.sent:
		s.take(ev)
		return ev
	case <-time.After(time.Hour):
		s.t.Fatal("the worker sends nothing more")
		return nil
	}
}

// ready waits for n Readys and nothing else.
func (s *serverEnd) ready(n int) {
	s.t.Helper()
	for range n {
		if ev := s.next(); ev.GetReady() == nil {
			s.t.Fatalf("the worker sent %v, want a Ready", ev)
		}
	}
}

// quiet fails the test if the worker sends anything within an hour.
func (s *serverEnd) quiet() {
	s.t.Helper()
	select {
	case ev := <-s.sent:
		s.t.Fatalf("the worker sent %v, want nothing", ev)
	case <-time.After(time.Hour):
	}
}

// assign answers a Ready with tasks that have these IDs, in the form of a batch
// unless there is exactly one.
func (s *serverEnd) assign(ids ...string) {
	tasks := make([]*workerpb.Task, len(ids))
	for i, id := range ids {
		tasks[i] = &workerpb.Task{Id: id}
	}
	s.assignTasks(tasks...)
}

func (s *serverEnd) assignTasks(tasks ...*workerpb.Task) {
	s.open--
	if len(tasks) == 1 {
		s.answers <- &workerpb.ServerEvent{Event: &workerpb.ServerEvent_Task{Task: &workerpb.TaskAssignment{Task: tasks[0]}}}
		return
	}
	s.answers <- &workerpb.ServerEvent{Event: &workerpb.ServerEvent_TaskBatch{TaskBatch: &workerpb.TaskBatch{Tasks: tasks}}}
}

// refuse answers a Ready with an error.
func (s *serverEnd) refuse(code string) {
	s.open--
	s.fail(code)
}

// fail sends an error that answers no Ready.
func (s *serverEnd) fail(code string) {
	s.answers <- &workerpb.ServerEvent{Event: &workerpb.ServerEvent_Error{Error: &workerpb.ServerError{Code: code, Message: "why"}}}
}

// handOut gives a slot a task and takes the result and the Ready that follow.
func (s *serverEnd) handOut(id string) {
	s.t.Helper()
	s.assign(id)
	if ev := s.next(); ev.GetResult().GetTaskId() != id {
		s.t.Fatalf("the worker sent %v, want the result of %s", ev, id)
	}
	s.ready(1)
}

// done is a handler with nothing to do.
func done(context.Context, Task) Result { return Completed(map[string]any{"ok": true}) }
