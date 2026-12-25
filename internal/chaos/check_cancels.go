package chaos

import "time"

// checkCancels is I11: a cancel holds. A task that waits ends CANCELLED at once
// and is not delivered after that. A task that a worker holds keeps its lease
// and shows the request: this delivery is its last, and only a result ends it in
// another way than CANCELLED. Nothing ends CANCELLED that nobody has asked to
// cancel.
func (c *checker) checkCancels() {
	for i := range c.ops {
		op := &c.ops[i]
		switch {
		case op.Kind == KindCancel:
			c.checkCancel(op)
		case op.Outcome != Ack:
		case op.Kind == KindHeartbeat:
			c.checkToldOfCancel(op)
		case op.Kind == KindResult && op.ResultStatus == StatusCancelled:
			c.checkAskedFor(op)
		}
	}
	for _, id := range c.taskIDs() {
		c.checkCancelledEnd(id)
	}
}

// checkCancel judges a cancel by its answer and by what became of the task.
func (c *checker) checkCancel(op *Op) {
	if op.Outcome != Ack || op.Task == nil {
		c.checkCancelFound(op)
		return
	}
	c.checkCancelAnswer(op)
	c.checkNoDeliveryAfter(op)
	c.checkCancelStands(op)
}

// checkCancelAnswer requires the answer to a cancel to show its task CANCELLED,
// or in progress with a request.
func (c *checker) checkCancelAnswer(op *Op) {
	t := op.Task
	requested := t.Status == StatusInProgress && t.CancelRequestedAt != ""
	if t.ID != op.TaskID || (t.Status != StatusCancelled && !requested) {
		c.fail(i11, "cancel-changed-nothing", op.TaskID, "the cancel sent at %s was acknowledged with task %s, %s without a request",
			stamp(op.Start), t.ID, t.Status)
	}
}

// checkNoDeliveryAfter requires that nobody gets a task once its cancel is
// acknowledged. When the answer says CANCELLED, nobody holds the task any more
// either: a cancel leaves a task to the worker that has it, and a claim does not
// return one that has ended, so one of the two answers is wrong.
func (c *checker) checkNoDeliveryAfter(op *Op) {
	for _, claim := range c.deliveries[op.TaskID] {
		if claim.Start.After(op.End) {
			c.fail(i11, "delivered-after-cancel", op.TaskID, "its cancel was acknowledged at %s, yet delivery %s claimed it at %s",
				stamp(op.End), claim.Delivery, stamp(claim.Start))
			return
		}
		if op.Task.Status == StatusCancelled && c.heldThrough(claim, claim.End, op.End) {
			c.fail(i11, "cancelled-under-valid-lease", op.TaskID, "a cancel was answered CANCELLED at %s, although delivery %s (%s, %ds lease from %s) still held the task",
				stamp(op.End), claim.Delivery, claim.Worker, claim.LeaseSeconds, stamp(claim.Start))
			return
		}
	}
}

// checkCancelStands requires the final state to agree with the answer to a
// cancel: CANCELLED is the end of the task, and a request stays on it as it was
// first made.
func (c *checker) checkCancelStands(op *Op) {
	t, ok := c.final.view(op.TaskID)
	switch {
	case !ok:
		c.fail(i11, "cancel-undone", op.TaskID, "the server acknowledged its cancel at %s, but no node can read it", stamp(op.End))
	case op.Task.Status == StatusCancelled && t.Status != StatusCancelled:
		c.fail(i11, "cancel-undone", op.TaskID, "a cancel was answered CANCELLED at %s, yet the task ended %s", stamp(op.End), t.Status)
	case t.CancelRequestedAt != op.Task.CancelRequestedAt || t.CancelReason != op.Task.CancelReason:
		c.fail(i11, "cancel-request-lost", op.TaskID, "the answer to the cancel sent at %s shows a request of %q for %q, and the task ended with one of %q for %q",
			stamp(op.Start), op.Task.CancelRequestedAt, op.Task.CancelReason, t.CancelRequestedAt, t.CancelReason)
	}
}

// checkCancelFound requires a cancel to find a task whose create was
// acknowledged before the cancel was sent, whichever node gets it.
func (c *checker) checkCancelFound(op *Op) {
	created := c.acked[op.TaskID]
	if op.Error == codeTaskNotFound && created != nil && created.End.Before(op.Start) {
		c.fail(i11, "cancel-missed-its-task", op.TaskID, "%s answered the cancel sent at %s with %s, although the create was acknowledged by %s",
			op.Node, stamp(op.Start), op.Error, stamp(created.End))
	}
}

// checkToldOfCancel requires an acknowledged heartbeat to tell the worker of a
// cancel that was acknowledged before it was sent, and of none that nobody had
// sent by then.
func (c *checker) checkToldOfCancel(op *Op) {
	if op.CancelRequested {
		if !c.askedBefore(op.TaskID, op.End) {
			c.fail(i11, "request-nobody-made", op.TaskID, "a heartbeat of delivery %s was told of a cancel at %s, before anybody had sent one",
				op.Delivery, stamp(op.End))
		}
		return
	}
	for _, cancel := range c.cancels[op.TaskID] {
		if cancel.Outcome == Ack && cancel.End.Before(op.Start) {
			c.fail(i11, "request-not-shown", op.TaskID, "the heartbeat of delivery %s sent at %s was not told of the cancel acknowledged by %s",
				op.Delivery, stamp(op.Start), stamp(cancel.End))
			return
		}
	}
}

// checkAskedFor requires somebody to have sent a cancel before the server
// acknowledges a CANCELLED result: a worker cannot withdraw a task by itself.
func (c *checker) checkAskedFor(op *Op) {
	if !c.askedBefore(op.TaskID, op.End) {
		c.fail(i11, "cancelled-result-unasked", op.TaskID, "the CANCELLED result of delivery %s was acknowledged at %s, before anybody had sent a cancel",
			op.Delivery, stamp(op.End))
	}
}

// checkCancelledEnd requires a task that ended CANCELLED to have been cancelled
// by somebody, and one that ended FAILED after a cancel request to have failed
// by the result of its worker: it does not run out of attempts any more.
func (c *checker) checkCancelledEnd(id string) {
	t, ok := c.final.view(id)
	switch {
	case !ok:
	case t.Status == StatusCancelled:
		c.checkCancelled(id)
	case t.Status == StatusFailed && t.CancelRequestedAt != "" && len(c.submitted(id, StatusFailed)) == 0:
		c.fail(i11, "cancel-request-ignored", id, "FAILED after %d of %d attempts and without a result, although a cancel was requested at %s",
			t.Attempts, t.MaxAttempts, t.CancelRequestedAt)
	}
}

// checkCancelled requires a CANCELLED task to have a result that says so, with
// the marker of a cancel or of a CANCELLED result that the server did not
// refuse.
func (c *checker) checkCancelled(id string) {
	asked := c.asked(id)
	if len(asked) == 0 {
		c.fail(i11, "cancelled-without-cancel", id, "CANCELLED, but nobody sent a cancel the server did not refuse")
		return
	}
	stored, ok := c.final.result(id)
	if !ok || stored.Status != StatusCancelled {
		c.fail(i11, "cancelled-without-result", id, "CANCELLED, but no node returns a result that says so")
		return
	}
	for _, op := range append(asked, c.submitted(id, StatusCancelled)...) {
		if op.Token == stored.Token {
			return
		}
	}
	c.fail(i11, "cancelled-for-another-reason", id, "stores the reason %q, which neither a cancel nor a worker gave without being refused", stored.Token)
}

// asked returns the cancels of a task that the server did not refuse:
// acknowledged ones and ones whose outcome is unknown.
func (c *checker) asked(id string) []*Op {
	var out []*Op
	for _, op := range c.cancels[id] {
		if !op.Outcome.refused() {
			out = append(out, op)
		}
	}
	return out
}

// askedBefore reports whether somebody may have asked to cancel the task before
// t.
func (c *checker) askedBefore(id string, t time.Time) bool {
	for _, op := range c.asked(id) {
		if op.Start.Before(t) {
			return true
		}
	}
	return false
}
