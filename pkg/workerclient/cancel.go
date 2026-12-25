package workerclient

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// ErrCancelRequested is the cause of the context of a handler when somebody has
// asked to cancel its task: context.Cause(ctx) wraps it, with the reason that was
// given. A context that ends because Run ends has another cause.
var ErrCancelRequested = errors.New("workerclient: somebody has asked to cancel the task")

const (
	// earlyCancelFor is how long the client remembers the cancel of a task it
	// does not have. The server sends a cancel and the assignment of its task
	// from two places, so a cancel right after the claim can come first. Most
	// of the others are about a task the client has just settled, and must not
	// meet a new task under the same ID later.
	earlyCancelFor = 10 * time.Second
	// maxEarlyCancels bounds how many of them it remembers.
	maxEarlyCancels = 256
)

// heldTasks are the tasks a session has got from the server and not settled yet.
// The zero value is ready to use.
type heldTasks struct {
	mu    sync.Mutex
	held  map[*heldTask]struct{}
	early map[string]earlyCancel // by task ID
}

// heldTask is one delivery of a task, with the context of its handler.
type heldTask struct {
	*workerpb.Task
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// earlyCancel is the cancel of a task the client does not have.
type earlyCancel struct {
	cause error
	at    time.Time
}

func (c earlyCancel) old() bool { return time.Since(c.at) >= earlyCancelFor }

// take makes the tasks of an assignment known, so that a cancel finds them from
// now on, also while they wait for their handler. The context of each ends with
// ctx at the latest.
func (h *heldTasks) take(ctx context.Context, tasks []*workerpb.Task) []*heldTask {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		h.held = make(map[*heldTask]struct{})
	}
	taken := make([]*heldTask, 0, len(tasks))
	for _, t := range tasks {
		task := &heldTask{Task: t}
		task.ctx, task.cancel = context.WithCancelCause(ctx)
		h.held[task] = struct{}{}
		if c, early := h.early[t.GetId()]; early {
			delete(h.early, t.GetId())
			if !c.old() {
				task.cancel(c.cause)
			}
		}
		taken = append(taken, task)
	}
	return taken
}

// settle forgets a task whose handler has returned.
func (h *heldTasks) settle(task *heldTask) {
	h.mu.Lock()
	delete(h.held, task)
	h.mu.Unlock()
	task.cancel(nil)
}

// stop ends the context of the task with this ID. A worker can have one task
// twice: its lease ran out and the server handed it out again.
func (h *heldTasks) stop(taskID, reason string) {
	cause := ErrCancelRequested
	if reason != "" {
		cause = fmt.Errorf("%w: %s", ErrCancelRequested, reason)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	found := false
	for task := range h.held {
		if task.GetId() == taskID {
			task.cancel(cause)
			found = true
		}
	}
	if !found {
		h.remember(taskID, earlyCancel{cause: cause, at: time.Now()})
	}
}

// remember keeps a cancel whose task may still come. The caller holds h.mu.
func (h *heldTasks) remember(taskID string, c earlyCancel) {
	if h.early == nil {
		h.early = make(map[string]earlyCancel)
	}
	if len(h.early) >= maxEarlyCancels {
		maps.DeleteFunc(h.early, func(_ string, c earlyCancel) bool { return c.old() })
	}
	if len(h.early) < maxEarlyCancels {
		h.early[taskID] = c
	}
}
