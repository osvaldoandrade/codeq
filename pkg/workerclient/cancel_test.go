package workerclient

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// takeOne is take for one task.
func (h *heldTasks) takeOne(ctx context.Context, id string) *heldTask {
	return h.take(ctx, []*workerpb.Task{{Id: id}})[0]
}

// stoppedBy reports whether a cancel ended the context of the task, and fails
// when it ended for another reason.
func stoppedBy(t *testing.T, task *heldTask, reason string) bool {
	t.Helper()
	if task.ctx.Err() == nil {
		return false
	}
	if cause := context.Cause(task.ctx); !errors.Is(cause, ErrCancelRequested) || !strings.HasSuffix(cause.Error(), reason) {
		t.Fatalf("the context of %s ended with %v; want ErrCancelRequested and the reason %q", task.GetId(), cause, reason)
	}
	return true
}

// TestACancelStopsItsTaskAlone, whichever of the deliveries this worker has.
func TestACancelStopsItsTaskAlone(t *testing.T) {
	var held heldTasks
	ctx := context.Background()
	batch := held.take(ctx, []*workerpb.Task{{Id: "t-1"}, {Id: "t-2"}, {Id: "t-3"}})
	again := held.takeOne(ctx, "t-2")

	held.stop("t-2", "withdrawn")
	if !stoppedBy(t, batch[1], "withdrawn") || !stoppedBy(t, again, "withdrawn") {
		t.Fatal("a delivery of the cancelled task goes on")
	}
	held.stop("t-3", "")
	if !stoppedBy(t, batch[2], ErrCancelRequested.Error()) {
		t.Fatal("a cancel without a reason does not stop its task")
	}
	if stoppedBy(t, batch[0], "") {
		t.Fatal("the cancel stopped another task")
	}

	// The end of one delivery leaves the other one within reach.
	first, second := held.takeOne(ctx, "t-4"), held.takeOne(ctx, "t-4")
	held.settle(first)
	if held.stop("t-4", "withdrawn"); !stoppedBy(t, second, "withdrawn") {
		t.Fatal("the cancel does not find the delivery that is left")
	}
	for _, task := range append(batch, again, second) {
		held.settle(task)
	}
	if len(held.held) != 0 {
		t.Fatalf("%d settled tasks are remembered", len(held.held))
	}
}

// TestTheEndOfRunIsNoCancel: a handler can tell a shutdown from a cancel.
func TestTheEndOfRunIsNoCancel(t *testing.T) {
	var held heldTasks
	ctx, shutDown := context.WithCancel(context.Background())
	task := held.takeOne(ctx, "t-1")
	shutDown()
	if task.ctx.Err() == nil || errors.Is(context.Cause(task.ctx), ErrCancelRequested) {
		t.Fatalf("the context ended with %v", context.Cause(task.ctx))
	}
}

// TestACancelCanComeBeforeItsTask: the task arrives with a context that has
// ended. The cancel is used up by it, and one whose task never comes gets old: a
// later task with the same ID is another one.
func TestACancelCanComeBeforeItsTask(t *testing.T) {
	var held heldTasks
	ctx := context.Background()
	held.stop("t-1", "withdrawn")
	if !stoppedBy(t, held.takeOne(ctx, "t-1"), "withdrawn") {
		t.Fatal("the task that came after its cancel goes on")
	}
	if stoppedBy(t, held.takeOne(ctx, "t-1"), "") {
		t.Fatal("one cancel stopped two tasks")
	}

	aged := earlyCancel{cause: ErrCancelRequested, at: time.Now().Add(-earlyCancelFor)}
	held.early["t-2"] = aged
	if stoppedBy(t, held.takeOne(ctx, "t-2"), "") {
		t.Fatal("an old cancel stopped a new task")
	}

	// Old ones make room for new ones, and there are never too many.
	for i := range maxEarlyCancels {
		held.early["old-"+strconv.Itoa(i)] = aged
	}
	for i := range maxEarlyCancels + 1 {
		held.stop("new-"+strconv.Itoa(i), "")
	}
	if len(held.early) != maxEarlyCancels {
		t.Fatalf("%d cancels are remembered, want %d", len(held.early), maxEarlyCancels)
	}
	if !stoppedBy(t, held.takeOne(ctx, "new-0"), "") {
		t.Fatal("a cancel that came while the old ones were there is forgotten")
	}
}

// TestCancelledTasksOfABatch: each handler of a batch gets the context of its
// own task, also when the cancel came before its turn, and the CANCELLED result
// goes out with the others.
func TestCancelledTasksOfABatch(t *testing.T) {
	ctx := context.Background()
	s := &session{ctx: ctx, tracer: otel.Tracer(tracerName), sendCh: make(chan *workerpb.WorkerEvent, 1)}
	batch := s.held.take(ctx, []*workerpb.Task{{Id: "t-1"}, {Id: "t-2"}, {Id: "t-3"}})
	s.dispatchBatch(func(ctx context.Context, task Task) Result {
		if task.ID == "t-1" {
			s.held.stop("t-3", "withdrawn")
		}
		if errors.Is(context.Cause(ctx), ErrCancelRequested) {
			return Cancelled()
		}
		return Completed(map[string]any{"ok": true})
	}, batch)
	results := (<-s.sendCh).GetResultBatch().GetResults()
	if len(results) != 3 {
		t.Fatalf("sent %d results, want 3", len(results))
	}
	for i, want := range []string{"COMPLETED", "COMPLETED", "CANCELLED"} {
		if results[i].Status != want || results[i].TaskId != batch[i].GetId() {
			t.Errorf("result %d is %+v, want %s", i, results[i], want)
		}
	}
	if len(s.held.held) != 0 {
		t.Errorf("%d tasks of the batch are still held", len(s.held.held))
	}
}
