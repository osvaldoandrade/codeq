package workerclient

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// TestResultsOnTheWire: the event the client sends for each disposition a
// handler can return.
func TestResultsOnTheWire(t *testing.T) {
	for name, tc := range map[string]struct {
		result Result
		want   *workerpb.WorkerEvent
	}{
		"completed": {
			Completed(map[string]any{"ok": true}),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Result{Result: &workerpb.Result{TaskId: "t", Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)}}},
		},
		"failed": {
			Failed("no such order"),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Result{Result: &workerpb.Result{TaskId: "t", Status: "FAILED", Error: "no such order"}}},
		},
		"cancelled": {
			Cancelled(),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Result{Result: &workerpb.Result{TaskId: "t", Status: "CANCELLED"}}},
		},
		"nack": {
			Nack(30, "busy"),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Nack{Nack: &workerpb.Nack{TaskId: "t", DelaySeconds: 30, Reason: "busy"}}},
		},
		"nack with a negative delay": {
			Nack(-1, ""),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Nack{Nack: &workerpb.Nack{TaskId: "t"}}},
		},
		"nack with backoff": {
			NackWithBackoff("busy"),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Nack{Nack: &workerpb.Nack{TaskId: "t", Backoff: true, Reason: "busy"}}},
		},
		"defer": {
			Defer(30, "no room"),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Defer{Defer: &workerpb.Defer{TaskId: "t", DelaySeconds: 30, Reason: "no room"}}},
		},
		"defer with a negative delay": {
			Defer(-1, ""),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Defer{Defer: &workerpb.Defer{TaskId: "t"}}},
		},
		"abandon": {
			Abandon(),
			&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Abandon{Abandon: &workerpb.Abandon{TaskId: "t"}}},
		},
	} {
		s := &session{ctx: context.Background(), sendCh: make(chan *workerpb.WorkerEvent, 1)}
		if err := s.applyResult("t", tc.result); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := <-s.sendCh; !proto.Equal(got, tc.want) {
			t.Errorf("%s: sent %v, want %v", name, got, tc.want)
		}
	}
}

// TestTaskKnowsItsDeadLetter: the handler of a dead-letter topic is told which
// task failed, and the handler of any other task that there is none.
func TestTaskKnowsItsDeadLetter(t *testing.T) {
	failed := time.Date(2026, 12, 25, 10, 0, 0, 5, time.UTC)
	got := protoToTask(&workerpb.Task{DeadLetter: &workerpb.DeadLetter{SourceCommand: "render", TaskId: "task-1", Attempts: 3, Error: "no disk", FailedAt: timestamppb.New(failed)}}).DeadLetter
	if want := (DeadLetter{SourceCommand: "render", TaskID: "task-1", Attempts: 3, Error: "no disk", FailedAt: failed}); got == nil || *got != want {
		t.Errorf("the dead letter is %+v, want %+v", got, want)
	}
	if got := protoToTask(&workerpb.Task{}).DeadLetter; got != nil {
		t.Errorf("a task that nobody failed comes from %+v", got)
	}
}
