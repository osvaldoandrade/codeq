package worker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const drainGrace = 15 * time.Second

// drainable is a node with one task, which it hands out first. A second Ready waits.
type drainable struct {
	Scheduler
	// late is a task that a claim has just committed when its wait ends.
	late   *domain.Task
	claims int
	// submitTakes is how long the store needs for a result.
	submitTakes time.Duration
	results     []string
	busy        bool
}

func (d *drainable) AwaitTask(_, wait context.Context, _ string, _ []domain.Command, _ int, _ string) (*domain.Task, error) {
	if d.claims++; d.claims == 1 {
		return &domain.Task{ID: "first"}, nil
	}
	<-wait.Done()
	return d.late, nil
}

func (d *drainable) Heartbeat(context.Context, string, string, string, int) (coretask.Extended, error) {
	return coretask.Extended{}, nil
}

func (d *drainable) Submit(_ context.Context, taskID string, _ domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	time.Sleep(d.submitTakes)
	d.results = append(d.results, taskID)
	return &domain.ResultRecord{}, nil
}

func (d *drainable) BatchSubmit(context.Context, []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	return nil, errors.New("not in this test")
}

func (s *readyStream) result(taskID string) {
	s.in <- &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: taskID, Status: "COMPLETED"}}}
}

// endsWith waits for the end of a stream, however long that takes on the clock of the test.
func endsWith(t *testing.T, ended <-chan error, want error) {
	t.Helper()
	if err := <-ended; !errors.Is(err, want) {
		t.Errorf("the stream ended with %v, want %v", err, want)
	}
}

// silent fails the test when the server has sent anything.
func (s *readyStream) silent(t *testing.T, after string) {
	t.Helper()
	synctest.Wait()
	select {
	case ev := <-s.sent:
		t.Errorf("%s the server sent %v", after, ev)
	default:
	}
}

// openDrainable opens a stream on a node whose streams a notice ends.
func openDrainable(t *testing.T, node *drainable) (stream *readyStream, notice *drain.Notice, ended <-chan error) {
	t.Helper()
	srv := readyServer(node)
	srv.Results, srv.Notice, srv.Sessions = node, drain.NewNotice(), NewSessions()
	srv.Sessions.Busy = func(workerID, tenantID string) bool { return node.busy && workerID == "w" && tenantID == "tenant-a" }
	stream, _, ended = openReadyStream(t, srv)
	return stream, srv.Notice, ended
}

// After Drain a worker gets no task and no answer to a Ready, and an answer to everything
// else, until it closes the stream.
func TestAWorkerReportsAfterDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &drainable{busy: true}
		stream, notice, ended := openDrainable(t, node)
		stream.ready(1)
		if got := stream.next(t).GetTask().GetTask().GetId(); got != "first" {
			t.Fatalf("the worker got the task %q", got)
		}
		stream.ready(1)
		stream.silent(t, "for a Ready without a task")

		notice.Give(time.Now().Add(drainGrace))
		if d := stream.next(t).GetDrain(); d.GetGraceSeconds() != 15 {
			t.Fatalf("the worker got %v, want Drain with 15 s", d)
		}
		stream.ready(1)
		stream.silent(t, "after Drain, for a Ready that waited and one that came later,")
		if node.claims != 2 {
			t.Errorf("%d claims, want the two from before Drain", node.claims)
		}
		time.Sleep(10 * time.Second) // the handler of the worker
		stream.in <- &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: "first"}}}
		if ack := stream.next(t).GetHeartbeatAck(); !ack.GetOk() {
			t.Errorf("the heartbeat got %v", ack)
		}
		stream.result("first")
		if ack := stream.next(t).GetResultAck(); !ack.GetOk() || ack.GetTaskId() != "first" {
			t.Errorf("the result got %v", ack)
		}
		close(stream.in)
		endsWith(t, ended, nil)
		stream.silent(t, "at the end")
	})
}

// A task whose claim was committed when the notice came goes out, and before Drain does.
func TestAnAssignmentOnItsWayComesBeforeDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, notice, _ := openDrainable(t, &drainable{claims: 1, late: &domain.Task{ID: "late"}})
		stream.ready(1)
		stream.silent(t, "for a Ready without a task")
		notice.Give(time.Now().Add(drainGrace))
		if got := stream.next(t).GetTask().GetTask().GetId(); got != "late" {
			t.Fatalf("the worker got the task %q first", got)
		}
		if stream.next(t).GetDrain() == nil {
			t.Fatal("no Drain after the task")
		}
	})
}

// The server ends the stream of a worker that does not know Drain. It waits for the
// result of a task that the worker holds, and for the time that Drain names at most.
func TestTheServerEndsTheStreamOfASilentWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, notice, ended := openDrainable(t, &drainable{busy: true})
		began := time.Now()
		notice.Give(began.Add(drainGrace))
		if stream.next(t).GetDrain() == nil {
			t.Fatal("no Drain")
		}
		endsWith(t, ended, drain.ErrEnded)
		if took := time.Since(began); took != drainGrace {
			t.Errorf("the stream of a worker with a task ended after %s, want %s", took, drainGrace)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		_, notice, ended := openDrainable(t, &drainable{})
		began := time.Now()
		notice.Give(began.Add(drainGrace))
		endsWith(t, ended, drain.ErrEnded)
		if took := time.Since(began); took > 2*time.Second {
			t.Errorf("the stream of a worker without a task ended after %s", took)
		}
	})
}

// What the server has taken gets its answer, also when the time is over, and what comes
// after that is not taken.
func TestAResultOnItsWayIsAnsweredBeforeTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &drainable{busy: true, submitTakes: drainGrace}
		stream, notice, ended := openDrainable(t, node)
		notice.Give(time.Now().Add(drainGrace))
		if stream.next(t).GetDrain() == nil {
			t.Fatal("no Drain")
		}
		time.Sleep(drainGrace - time.Second)
		stream.result("in time")
		time.Sleep(2 * time.Second)
		stream.result("too late")
		if ack := (<-stream.sent).GetResultAck(); !ack.GetOk() || ack.GetTaskId() != "in time" {
			t.Errorf("the result got %v", ack)
		}
		endsWith(t, ended, drain.ErrEnded)
		stream.silent(t, "at the end")
		if len(node.results) != 1 {
			t.Errorf("the node stored %v", node.results)
		}
	})
}

// A stream that opens on a node that stops is told so at once. On a node that is a member
// of its cluster again it stays.
func TestAStreamThatOpensAfterTheNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := readyServer(&drainable{})
		srv.Notice = drain.NewNotice()
		srv.Notice.Give(time.Now().Add(drainGrace))
		// The stream has not said who it is: it need not begin.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		silent := &readyStream{ctx: ctx, in: make(chan *workerv1.WorkerEvent), sent: make(chan *workerv1.ServerEvent, 1)}
		if err := srv.Stream(silent); !errors.Is(err, drain.ErrEnded) {
			t.Errorf("a stream without a Hello ended with %v", err)
		}
		srv.Notice.Renew()
		stream, _, ended := openReadyStream(t, srv)
		time.Sleep(24 * time.Hour)
		stream.silent(t, "on a node that serves it")
		close(stream.in)
		endsWith(t, ended, nil)
	})
}
