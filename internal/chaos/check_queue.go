package chaos

import (
	"sort"
	"strings"
	"time"
)

// checkDedup is I4: at most one task per (command, deduplicationKey) waits
// for its first claim. The first claim releases the key, so a task created
// with the key before that claim, or a create answered with a task after it,
// breaks the rule.
func (c *checker) checkDedup() {
	for _, group := range c.dedupGroups() {
		c.checkOneWaiting(group)
	}
	for i := range c.ops {
		c.checkJoin(&c.ops[i])
	}
}

// dedupGroups returns the tasks of every (command, deduplicationKey), each
// group ordered by creation time.
func (c *checker) dedupGroups() [][]Task {
	groups := map[string][]Task{}
	for _, id := range c.taskIDs() {
		t := c.views[id][0]
		if t.DedupKey == "" {
			continue
		}
		key := strings.ToLower(t.Command) + "\x00" + t.DedupKey
		groups[key] = append(groups[key], t)
	}
	out := make([][]Task, 0, len(groups))
	for _, key := range sortedKeys(groups) {
		g := groups[key]
		sort.SliceStable(g, func(i, j int) bool { return g[i].CreatedAt.Before(g[j].CreatedAt) })
		out = append(out, g)
	}
	return out
}

// checkOneWaiting compares each task of a key with the next one created: the
// later task must not have been created before the earlier one was first
// claimed. Both instants are the server's own, taken from its answers.
func (c *checker) checkOneWaiting(group []Task) {
	for i := 1; i < len(group); i++ {
		earlier, later := group[i-1], group[i]
		claimed, ok := c.firstClaimAt(earlier)
		if ok && later.CreatedAt.Before(claimed) {
			c.fail(i4, "created-while-another-waited", later.ID, "created at %s with deduplicationKey %q while %s, created at %s, was not claimed until %s",
				stamp(later.CreatedAt), later.DedupKey, earlier.ID, stamp(earlier.CreatedAt), stamp(claimed))
		}
	}
}

// firstClaimAt returns when the server first leased the task, if a worker saw
// that claim. The server stamps the task with the time of the claim, and the
// first one reports one attempt. A later one can report that too, because a
// delivery that was abandoned, or that found its client gone, does not count.
// The first one is therefore the earliest, and no claim without an answer may
// have had the task before it.
func (c *checker) firstClaimAt(t Task) (time.Time, bool) {
	claims := c.deliveries[t.ID]
	if len(claims) == 0 || claims[0].Task.Attempts != 1 {
		return time.Time{}, false
	}
	first := claims[0].Task.UpdatedAt
	for _, lost := range c.lostClaims {
		if lost.Start.Before(first) && lost.End.Add(c.opt.ClaimWait).After(t.CreatedAt) {
			return time.Time{}, false
		}
	}
	return first, true
}

// checkJoin requires a create with a deduplication key to be answered with a
// task of that key which no worker had claimed before the create was sent.
func (c *checker) checkJoin(op *Op) {
	if op.Kind != KindCreate || op.Outcome != Ack || op.DedupKey == "" || op.Task == nil {
		return
	}
	if op.Task.DedupKey != op.DedupKey || !strings.EqualFold(op.Task.Command, op.Command) {
		c.fail(i4, "joined-another-key", op.Task.ID, "create with deduplicationKey %q of %s was answered with a task of key %q of %s",
			op.DedupKey, op.Command, op.Task.DedupKey, op.Task.Command)
		return
	}
	for _, claim := range c.deliveries[op.Task.ID] {
		if claim.End.Before(op.Start) {
			c.fail(i4, "joined-claimed-task", op.Task.ID, "create %s sent at %s was answered with this task, which delivery %s had claimed by %s",
				op.Logical, stamp(op.Start), claim.Delivery, stamp(claim.End))
			return
		}
	}
}

// checkSchedule is I5: the schedule enqueues exactly one task per slot. The
// run's schedule fires every second into a command of its own, so its tasks
// are the tasks of that command.
func (c *checker) checkSchedule() {
	if c.opt.ScheduleCommand == "" {
		return
	}
	tasks := c.scheduleTasks()
	taskOf, slotOf := c.checkSlotRecords()
	c.checkOnePerSecond(tasks)
	c.checkAccountedFor(tasks, taskOf, slotOf)
	c.checkResumed(tasks)
}

func (c *checker) scheduleTasks() []Task {
	var tasks []Task
	for _, id := range c.taskIDs() {
		if t := c.views[id][0]; t.Command == c.opt.ScheduleCommand {
			tasks = append(tasks, t)
		}
	}
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].CreatedAt.Before(tasks[j].CreatedAt) })
	return tasks
}

// checkOnePerSecond relies on how the runner advances: after it enqueues the
// task of a slot it moves to the first whole second after now, and it fires
// a slot only once that second has come. Two tasks created within one
// wall-clock second therefore mean one slot fired twice.
func (c *checker) checkOnePerSecond(tasks []Task) {
	for i := 1; i < len(tasks); i++ {
		if tasks[i].CreatedAt.Unix() == tasks[i-1].CreatedAt.Unix() {
			c.fail(i5, "two-tasks-in-one-slot", tasks[i].ID, "created at %s, in the same second as %s at %s",
				stamp(tasks[i].CreatedAt), tasks[i-1].ID, stamp(tasks[i-1].CreatedAt))
		}
	}
}

// checkSlotRecords uses the schedule's own record of the slot it fired last
// and the task it enqueued for it: a slot names one task, a task belongs to
// one slot, and a task is not created before its slot. It returns the task
// recorded for each slot (by its second) and the slot recorded for each task.
func (c *checker) checkSlotRecords() (map[int64]string, map[string]time.Time) {
	taskOf := map[int64]string{}
	slotOf := map[string]time.Time{}
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindSchedule || op.Outcome != Ack || op.Schedule == nil || op.Schedule.LastTaskID == "" {
			continue
		}
		slot, id := op.Schedule.LastRunAt, op.Schedule.LastTaskID
		if _, seen := slotOf[id]; seen {
			continue
		}
		if other, taken := taskOf[slot.Unix()]; taken {
			c.fail(i5, "slot-has-two-tasks", id, "slot %s was recorded with task %s and with this one", stamp(slot), other)
		}
		taskOf[slot.Unix()], slotOf[id] = id, slot
		c.checkNotEarly(id, slot)
	}
	c.checkOneSlotPerTask(slotOf)
	return taskOf, slotOf
}

// checkAccountedFor finds a task no slot can account for. The runner fires
// the slots in order and moves past the time of each task it enqueues, so a
// task belongs to a slot later than the task before it and no later than
// its own creation. When the schedule recorded another task for every such
// slot, the task is a second one for a slot that already had its own.
func (c *checker) checkAccountedFor(tasks []Task, taskOf map[int64]string, slotOf map[string]time.Time) {
	for i := 1; i < len(tasks); i++ {
		task := tasks[i]
		if _, recorded := slotOf[task.ID]; recorded {
			continue
		}
		first, last := tasks[i-1].CreatedAt.Unix()+1, task.CreatedAt.Unix()
		if first > last || !allRecorded(taskOf, first, last) {
			continue
		}
		c.fail(i5, "task-without-slot", task.ID, "created at %s after %s at %s, but the schedule recorded another task for every slot from %s to %s",
			stamp(task.CreatedAt), tasks[i-1].ID, stamp(tasks[i-1].CreatedAt), stamp(time.Unix(first, 0)), stamp(time.Unix(last, 0)))
	}
}

// allRecorded reports whether a task is recorded for every slot of the
// seconds first to last.
func allRecorded(taskOf map[int64]string, first, last int64) bool {
	for second := first; second <= last; second++ {
		if _, ok := taskOf[second]; !ok {
			return false
		}
	}
	return true
}

// checkOneSlotPerTask reports a task the schedule recorded for a second slot
// after the first.
func (c *checker) checkOneSlotPerTask(first map[string]time.Time) {
	reported := map[string]bool{}
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindSchedule || op.Outcome != Ack || op.Schedule == nil {
			continue
		}
		id, slot := op.Schedule.LastTaskID, op.Schedule.LastRunAt
		if was, seen := first[id]; seen && !reported[id] && was.Unix() != slot.Unix() {
			reported[id] = true
			c.fail(i5, "task-has-two-slots", id, "recorded for slot %s and for slot %s", stamp(was), stamp(slot))
		}
	}
}

func (c *checker) checkNotEarly(id string, slot time.Time) {
	views := c.views[id]
	if len(views) > 0 && views[0].CreatedAt.Add(c.opt.ClockSlack).Before(slot) {
		c.fail(i5, "task-before-its-slot", id, "created at %s for the slot of %s", stamp(views[0].CreatedAt), stamp(slot))
	}
}

// checkResumed requires the schedule to fire again after the last fault is
// healed: a period with no leader delays slots, it does not stop them.
func (c *checker) checkResumed(tasks []Task) {
	var healed *Op
	for i := range c.ops {
		if c.ops[i].Kind == KindFault && c.ops[i].Fault == FaultFinalHeal {
			healed = &c.ops[i]
		}
	}
	if healed == nil {
		return
	}
	if n := len(tasks); n > 0 && tasks[n-1].CreatedAt.After(healed.End) {
		return
	}
	c.fail(i5, "schedule-did-not-resume", "", "no task of %s was created after the final heal at %s", c.opt.ScheduleCommand, stamp(healed.End))
}

// checkProgress is I6: after a fault that leaves a majority of nodes running
// and connected, some create is acknowledged within the recovery bound.
func (c *checker) checkProgress() {
	var acked []*Op
	for i := range c.ops {
		if op := &c.ops[i]; op.Kind == KindCreate && op.Outcome == Ack {
			acked = append(acked, op)
		}
	}
	for i := range c.ops {
		fault := &c.ops[i]
		if fault.Kind != KindFault || !fault.ExpectProgress {
			continue
		}
		if !ackedWithin(acked, fault.End, fault.End.Add(c.opt.Recovery)) {
			c.fail(i6, "no-write-after-fault", "", "no create was acknowledged within %s of %s %s at %s",
				c.opt.Recovery, fault.Fault, fault.Target, stamp(fault.End))
		}
	}
}

// ackedWithin reports whether one of the creates was both sent and
// acknowledged within [from, to].
func ackedWithin(acked []*Op, from, to time.Time) bool {
	for _, op := range acked {
		if !op.Start.Before(from) && !op.End.After(to) {
			return true
		}
	}
	return false
}
