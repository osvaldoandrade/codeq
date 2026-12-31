package chaos

import (
	"slices"
	"strings"
	"time"
)

// checkKeys is I12: no more tasks of a concurrency key are in progress at once
// than its limit allows, and an ordered queue delivers the tasks of a key one
// after the other, in the order of their creation.
func (c *checker) checkKeys() {
	for _, holds := range c.keyHolds() {
		c.checkKeyLimit(holds)
	}
	for _, tasks := range c.sequences() {
		c.checkSequence(tasks)
	}
}

// ---------- the limit ----------

// hold is a time during which a delivery certainly had its lease: from the answer
// to its claim until its worker may have given the task back or finished it, or
// until the lease may have run out.
type hold struct {
	claim    *Op
	from, to time.Time
}

func (c *checker) holdOf(claim *Op) hold {
	h := hold{claim: claim, from: claim.End, to: c.leaseFloor(claim)}
	// Whatever was sent for the task counts, also for a delivery that the history
	// does not have: the server does not ask which delivery a worker means.
	for _, op := range c.sentFor[claim.Task.ID] {
		if mayEndLease(op, claim) && op.Start.Before(h.to) {
			h.to = op.Start
		}
	}
	return h
}

// mayEndLease reports whether an operation of a worker may have ended the lease of a
// claim that returned the same task. The server knows a worker by its name, and not
// which delivery it means: a result that comes late for one delivery ends a later one
// of the same worker.
func mayEndLease(op, claim *Op) bool {
	if op.Kind == KindHeartbeat || op.Outcome.refused() || op.Worker != claim.Worker {
		return false
	}
	return op.Outcome != Ack || op.End.After(claim.Start)
}

// keyHolds returns the holds of the tasks of every concurrency key, those of one
// key in the order in which they began. A key belongs to the queue of its command.
func (c *checker) keyHolds() [][]hold {
	byKey := map[string][]hold{}
	for _, id := range sortedKeys(c.deliveries) {
		for _, claim := range c.deliveries[id] {
			if claim.Task.ConcurrencyKey == "" {
				continue
			}
			if h := c.holdOf(claim); h.from.Before(h.to) {
				key := strings.ToLower(claim.Task.Command) + "\x00" + claim.Task.ConcurrencyKey
				byKey[key] = append(byKey[key], h)
			}
		}
	}
	out := make([][]hold, 0, len(byKey))
	for _, key := range sortedKeys(byKey) {
		slices.SortStableFunc(byKey[key], func(a, b hold) int { return a.from.Compare(b.from) })
		out = append(out, byKey[key])
	}
	return out
}

// checkKeyLimit looks at each moment in which one more task of a key was
// certainly in progress.
func (c *checker) checkKeyLimit(holds []hold) {
	for i, h := range holds {
		others, limit := c.alongside(holds, i)
		if len(others) < limit {
			continue
		}
		c.fail(i12, "key-over-its-limit", h.claim.Task.ID, "delivery %s of concurrencyKey %q of %s was answered at %s while %d other tasks of the key were in progress; its limit is %d",
			h.claim.Delivery, h.claim.Task.ConcurrencyKey, h.claim.Task.Command, stamp(h.from), len(others), limit)
		c.out[len(c.out)-1].Related = others
		return
	}
}

// alongside returns the other tasks of a key that certainly were in progress when
// holds[i] began, and how many of them may be at once. A task starts when fewer
// tasks of its key are in progress than its own limit, so there are never more of
// them than the highest of their limits. That one task has two leases at once is
// for I2 to say.
func (c *checker) alongside(holds []hold, i int) (others []string, limit int) {
	h, ids := holds[i], map[string]bool{}
	limit = c.keyLimit(h.claim.Task)
	for _, before := range holds[:i] {
		if before.to.After(h.from) && before.claim.Task.ID != h.claim.Task.ID {
			limit = max(limit, c.keyLimit(before.claim.Task))
			ids[before.claim.Task.ID] = true
		}
	}
	return sortedKeys(ids), limit
}

// keyLimit is how many tasks of its key may be in progress with t.
func (c *checker) keyLimit(t *Task) int {
	if strings.EqualFold(t.Command, c.opt.OrderedCommand) {
		return 1
	}
	return max(1, t.ConcurrencyLimit)
}

// ---------- the order ----------

// sequenced is a task of an ordered queue with a concurrency key.
type sequenced struct {
	task Task
	// sent is when the first copy of its create was sent, and answered when one
	// of them was acknowledged. A task that was answered before another one was
	// sent is before it in the line of their key.
	sent, answered time.Time
	// delivered is the end of its first acknowledged claim, and zero if there is
	// none.
	delivered time.Time
	// alive is the last acknowledged operation that only a task that has not
	// ended allows, and nil if there is none.
	alive *Op
}

// sequences returns the tasks of every key of the ordered queue whose create was
// acknowledged, in the order of the answers.
func (c *checker) sequences() [][]sequenced {
	firstSent := c.firstSent()
	byKey := map[string][]sequenced{}
	for _, id := range sortedKeys(c.acked) {
		create := c.acked[id]
		if t := *create.Task; t.ConcurrencyKey != "" && strings.EqualFold(t.Command, c.opt.OrderedCommand) {
			s := sequenced{task: t, sent: firstSent[create.Logical], answered: create.End, alive: c.lastSign(id)}
			if claims := c.deliveries[id]; len(claims) > 0 {
				s.delivered = slices.MinFunc(claims, func(a, b *Op) int { return a.End.Compare(b.End) }).End
			}
			byKey[t.ConcurrencyKey] = append(byKey[t.ConcurrencyKey], s)
		}
	}
	out := make([][]sequenced, 0, len(byKey))
	for _, key := range sortedKeys(byKey) {
		slices.SortStableFunc(byKey[key], func(a, b sequenced) int { return a.answered.Compare(b.answered) })
		out = append(out, byKey[key])
	}
	return out
}

// firstSent returns, for each create, when its first copy was sent.
func (c *checker) firstSent() map[string]time.Time {
	first := map[string]time.Time{}
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindCreate {
			continue
		}
		if sent, seen := first[op.Logical]; !seen || op.Start.Before(sent) {
			first[op.Logical] = op.Start
		}
	}
	return first
}

// lastSign returns the last acknowledged operation of a task that says it had not
// ended when the operation was sent: a claim that returned it, or a heartbeat, a
// nack, an abandon or a result of a delivery. The server refuses all of them for a
// task that has ended.
func (c *checker) lastSign(id string) *Op {
	var last *Op
	look := func(op *Op) {
		if op.Outcome == Ack && (last == nil || op.Start.After(last.Start)) {
			last = op
		}
	}
	for _, claim := range c.deliveries[id] {
		look(claim)
		for _, op := range c.followups[claim.Delivery] {
			look(op)
		}
	}
	return last
}

// checkSequence requires that every task before another one has ended when that
// one is delivered.
func (c *checker) checkSequence(tasks []sequenced) {
	for i, later := range tasks {
		if later.delivered.IsZero() {
			continue
		}
		for _, earlier := range tasks[:i] {
			if earlier.alive == nil || !earlier.answered.Before(later.sent) || !later.delivered.Before(earlier.alive.Start) {
				continue
			}
			c.fail(i12, "delivered-out-of-order", later.task.ID, "delivered by %s, although %s was created before it with the same concurrencyKey %q and had not ended: its %s sent at %s was acknowledged",
				stamp(later.delivered), earlier.task.ID, later.task.ConcurrencyKey, earlier.alive.Kind, stamp(earlier.alive.Start))
			c.out[len(c.out)-1].Related = []string{earlier.task.ID}
			return
		}
	}
}
