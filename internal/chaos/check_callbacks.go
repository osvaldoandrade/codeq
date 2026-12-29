package chaos

import "slices"

// The types of the events (ADR 0026). The fifth one is about tasks with an absolute
// deadline, which the workload does not have.
const (
	eventCompleted    = "task.completed"
	eventFailed       = "task.failed"
	eventDeadLettered = "task.dead_lettered"
	eventCancelled    = "task.cancelled"
)

// checkCallbacks is I13: whoever a task names hears how it ended. The receiver
// accepts at least one callback for the task, whatever becomes of the node that
// owed it. All callbacks for the task are one event, and what the event says is
// what became of the task.
func (c *checker) checkCallbacks() {
	if c.opt.CallbacksSince.IsZero() {
		return
	}
	for _, id := range c.taskIDs() {
		if t, ok := c.final.view(id); ok && owesCallback(t, c.opt) {
			c.checkTold(t)
		}
	}
	for _, id := range sortedKeys(c.callbacks) {
		if _, ok := c.final.view(id); !ok {
			c.fail(i13, "callback-without-task", id, "%d callbacks arrived for it, but no node can read it", len(c.callbacks[id]))
		}
	}
}

// owesCallback reports whether the end of t has a callback that the cluster kept.
func owesCallback(t Task, opt Options) bool {
	return t.Webhook != "" && terminal(t.Status) && t.UpdatedAt.After(opt.CallbacksSince.Add(opt.ClockSlack))
}

// checkTold judges the callbacks for a task that has ended.
func (c *checker) checkTold(t Task) {
	calls := c.callbacks[t.ID]
	if !slices.ContainsFunc(calls, func(op *Op) bool { return op.Outcome == Ack }) {
		if !c.maybeTold[t.ID] {
			c.fail(i13, "callback-lost", t.ID, "it ended %s at %s, and its receiver accepted none of the %d callbacks that arrived",
				t.Status, stamp(t.UpdatedAt), len(calls))
		}
		return
	}
	first := calls[0].Event
	for _, op := range calls[1:] {
		if op.Event.ID != first.ID || op.Event.Digest != first.Digest {
			c.fail(i13, "callback-changed", t.ID, "it ended once, yet event %q with body %s arrived at %s and event %q with body %s at %s",
				first.ID, first.Digest, stamp(calls[0].Start), op.Event.ID, op.Event.Digest, stamp(op.Start))
			return
		}
	}
	c.checkEventIsTrue(t, *first)
}

// checkEventIsTrue requires an event to say of a task what the nodes say.
func (c *checker) checkEventIsTrue(t Task, event Event) {
	stored, hasResult := c.final.result(t.ID)
	want := eventCompleted
	switch {
	case t.Status == StatusCancelled:
		want = eventCancelled
	case t.Status == StatusFailed && c.sentByWorker(t.ID, stored):
		want = eventFailed
	case t.Status == StatusFailed:
		want = eventDeadLettered // its attempts ran out
	}
	if event.ID == "" || event.Type != want {
		c.fail(i13, "callback-untrue", t.ID, "event %q is a %q, and the end of the task is a %q", event.ID, event.Type, want)
		return
	}
	if event.Result.Status != t.Status || hasResult && event.Result.Token != stored.Token {
		c.fail(i13, "callback-untrue", t.ID, "event %q says that it ended %s with %q, and it ended %s with %q",
			event.ID, event.Result.Status, event.Result.Token, t.Status, stored.Token)
	}
}

// sentByWorker reports whether a worker has submitted what a task has as its result. A
// dead letter has a result as well, which the server has made of its last delivery.
func (c *checker) sentByWorker(id string, stored Result) bool {
	return slices.ContainsFunc(c.submitted(id, stored.Status), func(op *Op) bool { return op.Token == stored.Token })
}
