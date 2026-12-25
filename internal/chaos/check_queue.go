package chaos

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// checkDedup is I4: at most one task per (command, deduplicationKey) waits
// for its first claim. The first claim releases the key, and so does a cancel
// that comes before it. A task created with the key before that, or a create
// answered with a task after it, breaks the rule.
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
// claimed or cancelled. Both instants are the server's own, taken from its
// answers.
func (c *checker) checkOneWaiting(group []Task) {
	for i := 1; i < len(group); i++ {
		earlier, later := group[i-1], group[i]
		released, ok := c.keyReleasedAt(earlier.ID)
		if ok && later.CreatedAt.Before(released) {
			c.fail(i4, "created-while-another-waited", later.ID, "created at %s with deduplicationKey %q while %s, created at %s, waited until %s",
				stamp(later.CreatedAt), later.DedupKey, earlier.ID, stamp(earlier.CreatedAt), stamp(released))
		}
	}
}

// keyReleasedAt returns when the task stopped waiting for its first claim, if a
// client saw that. The server stamps the task with the time: in the answer to
// that claim, or as the time of a cancel when nobody has ever claimed the task.
func (c *checker) keyReleasedAt(id string) (time.Time, bool) {
	for _, claim := range c.deliveries[id] {
		if claim.Task.claims() == 1 {
			return claim.Task.UpdatedAt, true
		}
	}
	for _, t := range c.views[id] {
		if t.Status == StatusCancelled && t.claims() == 0 {
			return t.UpdatedAt, true
		}
	}
	return time.Time{}, false
}

// checkJoin requires a create with a deduplication key to be answered with a
// task of that key which still waited for its first claim when the create was
// sent.
func (c *checker) checkJoin(op *Op) {
	if op.Kind != KindCreate || op.Outcome != Ack || op.DedupKey == "" || op.Task == nil {
		return
	}
	if op.Task.DedupKey != op.DedupKey || !strings.EqualFold(op.Task.Command, op.Command) {
		c.fail(i4, "joined-another-key", op.Task.ID, "create with deduplicationKey %q of %s was answered with a task of key %q of %s",
			op.DedupKey, op.Command, op.Task.DedupKey, op.Task.Command)
		return
	}
	c.checkJoinedInTime(op)
}

// checkJoinedInTime requires that no worker had claimed the task a create was
// answered with, and that nobody had cancelled it, before the create was sent.
func (c *checker) checkJoinedInTime(op *Op) {
	for _, claim := range c.deliveries[op.Task.ID] {
		if claim.End.Before(op.Start) {
			c.fail(i4, "joined-claimed-task", op.Task.ID, "create %s sent at %s was answered with this task, which delivery %s had claimed by %s",
				op.Logical, stamp(op.Start), claim.Delivery, stamp(claim.End))
			return
		}
	}
	for _, cancel := range c.cancels[op.Task.ID] {
		if cancel.Outcome == Ack && cancel.End.Before(op.Start) {
			c.fail(i4, "joined-cancelled-task", op.Task.ID, "create %s sent at %s was answered with this task, whose cancel had been acknowledged by %s",
				op.Logical, stamp(op.Start), stamp(cancel.End))
			return
		}
	}
}

// checkSchedules is I5: a schedule enqueues exactly one task for each slot that
// it fires. The schedules of a run fire every second, each into a command of
// its own, so the tasks of a schedule are the tasks of that command. Which
// slots of a time without a leader fire is up to the catch-up policy: the
// schedule with the defaults fires one, the other one all of them.
func (c *checker) checkSchedules() {
	if command := c.opt.ScheduleCommand; command != "" {
		tasks := c.scheduleTasks(command)
		taskOf, slotOf := c.checkSlotRecords(command)
		c.checkOnePerSecond(tasks)
		c.checkAccountedFor(tasks, taskOf, slotOf)
		c.checkResumed(command, tasks)
	}
	if command := c.opt.CatchUpCommand; command != "" {
		tasks := c.scheduleTasks(command)
		_, slotOf := c.checkSlotRecords(command)
		c.checkEverySlot(tasks, slotOf)
		c.checkResumed(command, tasks)
	}
}

// scheduleTasks returns the tasks of a schedule, the oldest first.
func (c *checker) scheduleTasks(command string) []Task {
	var tasks []Task
	for _, id := range c.taskIDs() {
		if t := c.views[id][0]; t.Command == command {
			tasks = append(tasks, t)
		}
	}
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].CreatedAt.Before(tasks[j].CreatedAt) })
	return tasks
}

// checkOnePerSecond relies on how the runner advances a schedule with the
// defaults: after it enqueues the task of a slot it moves to the first whole
// second after now, and it fires a slot only once that second has come. Two
// tasks created within one wall-clock second therefore mean one slot fired
// twice.
func (c *checker) checkOnePerSecond(tasks []Task) {
	for i := 1; i < len(tasks); i++ {
		if tasks[i].CreatedAt.Unix() == tasks[i-1].CreatedAt.Unix() {
			c.fail(i5, "two-tasks-in-one-slot", tasks[i].ID, "created at %s, in the same second as %s at %s",
				stamp(tasks[i].CreatedAt), tasks[i-1].ID, stamp(tasks[i-1].CreatedAt))
		}
	}
}

// slotRecord says which task a schedule recorded for a slot.
type slotRecord struct {
	slot time.Time
	task string
}

// slotRecords returns what a schedule said at each read about the slots it had
// fired: the history it keeps, the oldest entry first, and the last slot.
func (c *checker) slotRecords(command string) []slotRecord {
	var records []slotRecord
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindSchedule || op.Outcome != Ack || op.Schedule == nil || op.Command != command {
			continue
		}
		for _, run := range slices.Backward(op.Schedule.RecentRuns) {
			records = append(records, slotRecord{slot: run.Slot, task: run.TaskID})
		}
		records = append(records, slotRecord{slot: op.Schedule.LastRunAt, task: op.Schedule.LastTaskID})
	}
	return slices.DeleteFunc(records, func(r slotRecord) bool { return r.task == "" })
}

// checkSlotRecords uses the schedule's own record of the slots it fired and
// the task it enqueued for each: a slot names one task, a task belongs to one
// slot, a task is not created before its slot, and it is still there at the
// end. It returns the task recorded for each slot (by its second) and the slot
// recorded for each task.
func (c *checker) checkSlotRecords(command string) (map[int64]string, map[string]time.Time) {
	taskOf := map[int64]string{}
	slotOf := map[string]time.Time{}
	records := c.slotRecords(command)
	for _, r := range records {
		if _, seen := slotOf[r.task]; seen {
			continue
		}
		if other, taken := taskOf[r.slot.Unix()]; taken {
			c.fail(i5, "slot-has-two-tasks", r.task, "slot %s was recorded with task %s and with this one", stamp(r.slot), other)
		}
		taskOf[r.slot.Unix()], slotOf[r.task] = r.task, r.slot
		c.checkNotEarly(r.task, r.slot)
		if _, there := c.final.view(r.task); !there {
			c.fail(i5, "recorded-task-missing", r.task, "recorded for slot %s, but no node returns it", stamp(r.slot))
		}
	}
	c.checkOneSlotPerTask(records, slotOf)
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

// checkEverySlot holds the schedule that fires every slot it missed to one task
// for each of them. Once there is a leader again it fires the missed slots one
// after the other, so their tasks may all share a second. But it fires them in
// order: from one slot that it recorded to the next one, there are as many
// tasks as slots. A slot that fired twice makes one more, and a slot that was
// given up makes one less.
func (c *checker) checkEverySlot(tasks []Task, slotOf map[string]time.Time) {
	last := -1 // the last task whose slot is recorded
	for i := range tasks {
		slot, recorded := slotOf[tasks[i].ID]
		if !recorded {
			continue
		}
		if last >= 0 {
			c.checkTaskCount(tasks[last+1:i+1], slotOf[tasks[last].ID], slot)
		}
		last = i
	}
}

// checkTaskCount requires one task for each slot after from up to to. The last
// of the tasks is the one recorded for to.
func (c *checker) checkTaskCount(tasks []Task, from, to time.Time) {
	slots := int(to.Unix() - from.Unix())
	if len(tasks) == slots {
		return
	}
	rule := "more-tasks-than-slots"
	if len(tasks) < slots {
		rule = "slot-without-task"
	}
	ids := make([]string, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	c.fail(i5, rule, ids[len(ids)-1], "created for slot %s: %d tasks were created for the %d slots after %s up to that one",
		stamp(to), len(tasks), slots, stamp(from))
	c.out[len(c.out)-1].Related = ids[:len(ids)-1]
}

// checkOneSlotPerTask reports a task the schedule recorded for a second slot
// after the first.
func (c *checker) checkOneSlotPerTask(records []slotRecord, first map[string]time.Time) {
	reported := map[string]bool{}
	for _, r := range records {
		if was := first[r.task]; !reported[r.task] && was.Unix() != r.slot.Unix() {
			reported[r.task] = true
			c.fail(i5, "task-has-two-slots", r.task, "recorded for slot %s and for slot %s", stamp(was), stamp(r.slot))
		}
	}
}

func (c *checker) checkNotEarly(id string, slot time.Time) {
	views := c.views[id]
	if len(views) > 0 && views[0].CreatedAt.Add(c.opt.ClockSlack).Before(slot) {
		c.fail(i5, "task-before-its-slot", id, "created at %s for the slot of %s", stamp(views[0].CreatedAt), stamp(slot))
	}
}

// checkResumed requires a schedule to fire again after the last fault is
// healed: a period with no leader delays slots, it does not stop them.
func (c *checker) checkResumed(command string, tasks []Task) {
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
	c.fail(i5, "schedule-did-not-resume", "", "no task of %s was created after the final heal at %s", command, stamp(healed.End))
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
