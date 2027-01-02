package chaos

import (
	"sort"
	"strings"
	"time"
)

// Invariant numbers, as docs/resilience.md lists them.
const (
	i1  = "I1"
	i2  = "I2"
	i3  = "I3"
	i4  = "I4"
	i5  = "I5"
	i6  = "I6"
	i7  = "I7"
	i8  = "I8"
	i9  = "I9"
	i10 = "I10"
	i11 = "I11"
	i12 = "I12"
	i13 = "I13"
	i14 = "I14"
)

// checkAcknowledged is I1: every acknowledged create is, once the faults are
// healed and the workers have run, finished exactly once and readable.
func (c *checker) checkAcknowledged() {
	for _, id := range c.taskIDs() {
		c.checkReadable(id)
		c.checkOutcome(id)
		c.checkNotRedelivered(id)
		c.checkFinishedOnce(id)
	}
}

// checkReadable requires every node to return an acknowledged task, and
// every task a node returns to be finished.
func (c *checker) checkReadable(id string) {
	_, acked := c.acked[id]
	var missing, unfinished []string
	for _, n := range c.final.Nodes {
		t, ok := n.Tasks[id]
		switch {
		case !ok:
			missing = append(missing, n.Node)
		case !terminal(t.Status):
			unfinished = append(unfinished, n.Node+"="+t.Status)
		}
	}
	if acked && len(missing) > 0 {
		c.fail(i1, "acked-task-missing", id, "its create was acknowledged, but %s cannot read it", strings.Join(missing, ", "))
	}
	if len(unfinished) == 0 {
		return
	}
	// A task the server said was finished is its own case: the server did
	// not lose track of the task, it took an acknowledged result back.
	if c.resultAcknowledged(id) {
		c.fail(i1, "acknowledged-result-undone", id, "the server acknowledged a result for it, yet it is not finished after the queues drained (%s)",
			strings.Join(unfinished, ", "))
		return
	}
	c.fail(i1, "task-not-finished", id, "not finished after the queues drained (%s; create acknowledged: %t)",
		strings.Join(unfinished, ", "), acked)
}

// resultAcknowledged reports whether the server acknowledged a result for
// the task.
func (c *checker) resultAcknowledged(id string) bool {
	for _, op := range c.results[id] {
		if op.Outcome == Ack {
			return true
		}
	}
	return false
}

// checkOutcome requires a finished task to have finished for a reason a
// client can name: a result some worker submitted, or its attempts ran out.
// I11 asks the same of a task that ends CANCELLED.
func (c *checker) checkOutcome(id string) {
	t, ok := c.final.view(id)
	if !ok || !terminal(t.Status) {
		return
	}
	c.checkResultStands(id, t)
	switch t.Status {
	case StatusCompleted:
		c.checkCompleted(id)
	case StatusFailed:
		c.checkFailed(id, t)
	}
}

// checkResultStands requires a task with an acknowledged result to end as that
// result says. Neither a cancel nor the end of a lease may replace it.
func (c *checker) checkResultStands(id string, t Task) {
	for _, op := range c.results[id] {
		if op.Outcome == Ack && op.ResultStatus != t.Status {
			c.fail(i1, "acknowledged-result-replaced", id, "the server acknowledged the %s result of delivery %s at %s, yet the task ended %s",
				op.ResultStatus, op.Delivery, stamp(op.End), t.Status)
			return
		}
	}
}

func (c *checker) checkCompleted(id string) {
	stored, ok := c.final.result(id)
	if !ok {
		c.fail(i1, "completed-without-result", id, "COMPLETED, but no node returns a result")
		return
	}
	submitted := c.submitted(id, StatusCompleted)
	if len(submitted) == 0 {
		c.fail(i1, "completed-without-submission", id, "COMPLETED, but no worker submitted a result the server did not refuse")
		return
	}
	for _, op := range submitted {
		if op.Token == stored.Token {
			return
		}
	}
	c.fail(i1, "stored-result-not-submitted", id, "stores result %q, which no worker submitted without being refused", stored.Token)
}

// checkFailed accepts a FAILED task when a worker reported a failure or the
// server's own record shows the attempts ran out (the dead-letter rule).
func (c *checker) checkFailed(id string, t Task) {
	if len(c.submitted(id, StatusFailed)) > 0 {
		return
	}
	if t.MaxAttempts > 0 && t.Attempts >= t.MaxAttempts {
		return
	}
	c.fail(i1, "failed-without-cause", id, "FAILED after %d of %d attempts and no worker reported a failure", t.Attempts, t.MaxAttempts)
}

// submitted returns the results of the given status that the server did not
// refuse: acknowledged ones and ones whose outcome is unknown.
func (c *checker) submitted(id, status string) []*Op {
	var out []*Op
	for _, op := range c.results[id] {
		if op.ResultStatus == status && !op.Outcome.refused() {
			out = append(out, op)
		}
	}
	return out
}

// checkNotRedelivered requires a finished task to stay finished: once a result
// is acknowledged no later claim may return the task. It does not matter whether
// the lease still stood. The server may refuse a result that comes late, but not
// take back one it accepted.
func (c *checker) checkNotRedelivered(id string) {
	for _, res := range c.results[id] {
		if res.Outcome != Ack {
			continue
		}
		for _, claim := range c.deliveries[id] {
			if claim.Start.After(res.End) {
				c.fail(i1, "delivered-after-finish", id, "the result of delivery %s was acknowledged at %s, yet delivery %s claimed it at %s",
					res.Delivery, stamp(res.End), claim.Delivery, stamp(claim.Start))
				return
			}
		}
	}
}

// checkFinishedOnce requires a finished task to accept no further result:
// whoever sends one after the first acknowledgement, the task is no longer in
// progress.
func (c *checker) checkFinishedOnce(id string) {
	for _, first := range c.results[id] {
		if first.Outcome != Ack {
			continue
		}
		for _, later := range c.results[id] {
			if later.Outcome == Ack && later.Start.After(first.End) {
				c.fail(i1, "finished-twice", id, "the result of delivery %s was acknowledged at %s, yet the one delivery %s sent at %s was acknowledged too",
					first.Delivery, stamp(first.End), later.Delivery, stamp(later.Start))
				return
			}
		}
	}
}

// checkIdempotency is I3: a create that names its task, by taskId or by
// idempotencyKey, yields one task however often it is retried.
func (c *checker) checkIdempotency() {
	c.checkOneTaskPerCreate()
	c.checkIdempotencyKeys()
	for i := range c.ops {
		c.checkCreateAnswer(&c.ops[i])
	}
	for _, id := range c.taskIDs() {
		c.checkSameCreation(id)
	}
}

// checkOneTaskPerCreate uses the key every create puts in its payload: two
// tasks carrying the same key came from one create.
func (c *checker) checkOneTaskPerCreate() {
	tasks := map[string]map[string]bool{}
	for id, views := range c.views {
		for _, v := range views {
			if v.Logical == "" {
				continue
			}
			if tasks[v.Logical] == nil {
				tasks[v.Logical] = map[string]bool{}
			}
			tasks[v.Logical][id] = true
		}
	}
	for _, logical := range sortedKeys(tasks) {
		if ids := sortedKeys(tasks[logical]); len(ids) > 1 {
			c.fail(i3, "create-made-two-tasks", ids[0], "create %s made %d tasks: %s", logical, len(ids), strings.Join(ids, ", "))
			c.out[len(c.out)-1].Related = ids[1:]
		}
	}
}

func (c *checker) checkIdempotencyKeys() {
	tasks := map[string]map[string]bool{}
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindCreate || op.Outcome != Ack || op.IdemKey == "" || op.Task == nil {
			continue
		}
		if tasks[op.IdemKey] == nil {
			tasks[op.IdemKey] = map[string]bool{}
		}
		tasks[op.IdemKey][op.Task.ID] = true
	}
	for _, key := range sortedKeys(tasks) {
		if ids := sortedKeys(tasks[key]); len(ids) > 1 {
			c.fail(i3, "idempotency-key-two-tasks", ids[0], "creates with idempotencyKey %s were answered with %d tasks: %s", key, len(ids), strings.Join(ids, ", "))
			c.out[len(c.out)-1].Related = ids[1:]
		}
	}
}

// checkCreateAnswer requires an acknowledged create to be answered with the task that
// it names, and with its own task in any case. Only a deduplicated create may join the
// task of another.
func (c *checker) checkCreateAnswer(op *Op) {
	if op.Kind != KindCreate || op.Outcome != Ack || op.Task == nil {
		return
	}
	if op.TaskID != "" && op.Task.ID != op.TaskID {
		c.fail(i3, "create-answered-other-id", op.Task.ID, "create asked for taskId %s", op.TaskID)
	}
	if op.DedupKey == "" && op.Task.Logical != op.Logical {
		c.fail(i3, "create-answered-other-task", op.Task.ID, "create %s was answered with the task of create %s", op.Logical, op.Task.Logical)
	}
}

// checkSameCreation requires every view of a task to carry one creation
// time: a second one means the task was created again under the same ID. A view
// without one is the answer to a create on a stream, which has only the ID.
func (c *checker) checkSameCreation(id string) {
	var first time.Time
	for _, v := range c.views[id] {
		switch {
		case v.CreatedAt.IsZero():
		case first.IsZero():
			first = v.CreatedAt
		case !v.CreatedAt.Equal(first):
			c.fail(i3, "task-created-twice", id, "seen with creation times %s and %s", stamp(first), stamp(v.CreatedAt))
			return
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
