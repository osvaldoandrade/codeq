package chaos

import (
	"fmt"
	"strings"
	"time"
)

// checkConvergence is I7: once the faults are healed and the queues are
// drained, every node holds the same tasks, results and counters.
func (c *checker) checkConvergence() {
	if len(c.final.Nodes) == 0 {
		return
	}
	for _, id := range c.taskIDs() {
		c.checkSameTask(id)
		c.checkSameResult(id)
	}
	c.checkSameQueues()
	c.noteStaleCounters()
}

// noteObservations records what a reader of the report should know although
// no invariant covers it.
func (c *checker) noteObservations() {
	c.noteRefusedAsClientErrors()
	c.noteRedeliveredAfterResult()
}

// noteRedeliveredAfterResult counts the tasks a claim returned after the
// server had acknowledged a result for them. When that result came under a
// valid lease it is a violation (I1) and not counted here. Otherwise the
// first lease had run out, and delivery at least once permits the second
// delivery; but the server held the result and had said so.
func (c *checker) noteRedeliveredAfterResult() {
	count, example := 0, ""
	for _, id := range sortedKeys(c.deliveries) {
		res, claim := c.claimedAfterLateResult(id)
		if res == nil {
			continue
		}
		count++
		if example == "" {
			example = fmt.Sprintf("%s: result acknowledged at %s, claimed again at %s", id, stamp(res.End), stamp(claim.Start))
		}
	}
	if count > 0 {
		c.note(NoteRedeliveredAfterResult, "%d tasks were delivered again after the server had acknowledged a result for them, for example %s", count, example)
	}
}

// claimedAfterLateResult returns an acknowledged result of the task that
// did not come under a certainly valid lease, and a claim that returned the
// task after it; nil when there is no such pair.
func (c *checker) claimedAfterLateResult(id string) (result, claim *Op) {
	for _, res := range c.results[id] {
		if res.Outcome != Ack || c.inLease(res) {
			continue
		}
		for _, later := range c.deliveries[id] {
			if later.Start.After(res.End) {
				return res, later
			}
		}
	}
	return nil, nil
}

// checkForwardReads is I8: the store of a node never goes back in time, not
// across a restart either. A node that returned the schedule after one slot
// does not return it after an earlier one later. Reads are local and may lag
// behind the other nodes; this compares a node with its own past.
func (c *checker) checkForwardReads() {
	latest := map[string]*Op{}
	reported := map[string]bool{}
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindSchedule || op.Outcome != Ack || op.Schedule == nil {
			continue
		}
		prev := latest[op.Node]
		if prev == nil || !op.Schedule.LastRunAt.Before(prev.Schedule.LastRunAt) {
			latest[op.Node] = op
			continue
		}
		if op.Start.After(prev.End) && !reported[op.Node] {
			reported[op.Node] = true
			c.fail(i8, "store-went-back", "", "%s returned the schedule after slot %s at %s and after %s at %s: its store went back in time",
				op.Node, stamp(prev.Schedule.LastRunAt), stamp(prev.End), earlierSlot(op.Schedule.LastRunAt), stamp(op.End))
		}
	}
}

func earlierSlot(slot time.Time) string {
	if slot.IsZero() {
		return "no slot at all"
	}
	return "the earlier slot " + stamp(slot)
}

// noteRefusedAsClientErrors counts the writes the server answered with a
// 4xx that names a replication failure. The request was valid; a client
// that trusts the status will not send it again.
func (c *checker) noteRefusedAsClientErrors() {
	count, example := 0, ""
	for i := range c.ops {
		op := &c.ops[i]
		if op.Status >= 400 && op.Status < 500 && strings.Contains(op.Error, "raft") {
			count++
			example = fmt.Sprintf("%s: %d %q", op.Kind, op.Status, op.Error)
		}
	}
	if count > 0 {
		c.note(NoteClientErrorForReplication, "%d writes that failed in replication were answered with a client error, for example %s", count, example)
	}
}

func (c *checker) checkSameTask(id string) {
	first, has := c.final.Nodes[0].Tasks[id]
	for _, n := range c.final.Nodes[1:] {
		other, ok := n.Tasks[id]
		if ok != has || (ok && !first.same(other)) {
			c.fail(i7, "nodes-disagree-on-task", id, "%s", c.describeTask(id))
			return
		}
	}
}

func (c *checker) checkSameResult(id string) {
	first, has := c.final.Nodes[0].Results[id]
	for _, n := range c.final.Nodes[1:] {
		other, ok := n.Results[id]
		if ok != has || other != first {
			c.fail(i7, "nodes-disagree-on-result", id, "%s", c.describeResult(id))
			return
		}
	}
}

func (c *checker) checkSameQueues() {
	for _, cmd := range sortedKeys(c.final.Nodes[0].Queues) {
		first := c.final.Nodes[0].Queues[cmd]
		for _, n := range c.final.Nodes[1:] {
			if n.Queues[cmd] != first {
				c.fail(i7, "nodes-disagree-on-queue", "", "%s: %s", cmd, c.describeQueue(cmd))
				break
			}
		}
	}
}

// noteStaleCounters reports counters that say tasks still wait when every
// task of the command is finished. Listings skip such index entries by
// design, so this is a note, not a violation.
func (c *checker) noteStaleCounters() {
	unfinished := map[string]bool{}
	for _, n := range c.final.Nodes {
		for _, t := range n.Tasks {
			if !terminal(t.Status) {
				unfinished[t.Command] = true
			}
		}
	}
	for _, n := range c.final.Nodes {
		for _, cmd := range sortedKeys(n.Queues) {
			if q := n.Queues[cmd]; q.waiting() > 0 && !unfinished[cmd] {
				c.note(NoteStaleCounter, "%s counts %d ready, %d delayed and %d in progress for %s, but every task of it is finished",
					n.Node, q.Ready, q.Delayed, q.InProgress, cmd)
			}
		}
	}
}

func (c *checker) describeTask(id string) string {
	parts := make([]string, 0, len(c.final.Nodes))
	for _, n := range c.final.Nodes {
		t, ok := n.Tasks[id]
		if !ok {
			parts = append(parts, n.Node+": absent")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s, %d attempts, worker %q, updated %s", n.Node, t.Status, t.Attempts, t.WorkerID, stamp(t.UpdatedAt)))
	}
	return strings.Join(parts, "; ")
}

func (c *checker) describeResult(id string) string {
	parts := make([]string, 0, len(c.final.Nodes))
	for _, n := range c.final.Nodes {
		r, ok := n.Results[id]
		if !ok {
			parts = append(parts, n.Node+": no result")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s %q", n.Node, r.Status, r.Token))
	}
	return strings.Join(parts, "; ")
}

func (c *checker) describeQueue(cmd string) string {
	parts := make([]string, 0, len(c.final.Nodes))
	for _, n := range c.final.Nodes {
		q := n.Queues[cmd]
		parts = append(parts, fmt.Sprintf("%s: ready %d, delayed %d, in progress %d, dlq %d", n.Node, q.Ready, q.Delayed, q.InProgress, q.DLQ))
	}
	return strings.Join(parts, "; ")
}
