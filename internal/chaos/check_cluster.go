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

// checkForwardReads is I8: the store of a node never goes back in time, not
// across a restart either. A node that returned a schedule after one slot
// does not return it after an earlier one later. Reads are local and may lag
// behind the other nodes; this compares a node with its own past.
func (c *checker) checkForwardReads() {
	type reads struct{ node, command string }
	latest := map[reads]*Op{}
	reported := map[string]bool{}
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindSchedule || op.Outcome != Ack || op.Schedule == nil {
			continue
		}
		of := reads{op.Node, op.Command}
		prev := latest[of]
		if prev == nil || !op.Schedule.LastRunAt.Before(prev.Schedule.LastRunAt) {
			latest[of] = op
			continue
		}
		if op.Start.After(prev.End) && !reported[op.Node] {
			reported[op.Node] = true
			c.fail(i8, "store-went-back", "", "%s returned the schedule of %s after slot %s at %s and after %s at %s: its store went back in time",
				op.Node, op.Command, stamp(prev.Schedule.LastRunAt), stamp(prev.End), earlierSlot(op.Schedule.LastRunAt), stamp(op.End))
		}
	}
}

func earlierSlot(slot time.Time) string {
	if slot.IsZero() {
		return "no slot at all"
	}
	return "the earlier slot " + stamp(slot)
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
		parts = append(parts, fmt.Sprintf("%s: ready %d, delayed %d, in progress %d, dlq %d, paused %t", n.Node, q.Ready, q.Delayed, q.InProgress, q.DLQ, q.Paused))
	}
	return strings.Join(parts, "; ")
}
