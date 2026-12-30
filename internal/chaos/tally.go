package chaos

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Tally counts the operations of a history, for the summary a scenario logs.
type Tally struct {
	// Counts holds the operations of each kind by outcome.
	Counts map[Kind]map[Outcome]int
	// Unknown holds the operations whose outcome is unknown, by kind, HTTP
	// status and error, so that an answer the server should not give (a 500,
	// say) stands out.
	Unknown map[string]int
	// Faults is the number of faults the nemesis injected.
	Faults int

	// The rest says how much the run gave each invariant to check.

	// Resent is the number of creates that name their task (by taskId or
	// idempotencyKey) and were sent more than once; Replayed is how many
	// acknowledgements answered such a create with a task that already
	// existed when the copy was sent.
	Resent, Replayed int
	// Joined is the number of creates with a deduplication key that were
	// answered with the task of another create.
	Joined int
	// InBatches is the number of creates that came in a batch, whatever became of
	// them, and Batched how many of them were acknowledged.
	InBatches, Batched int
	// Deliveries is the number of claims that returned a task, and
	// Redelivered the number of tasks more than one claim returned.
	Deliveries, Redelivered int
	// Slots is the number of slots the schedules were seen to have fired, and
	// CaughtUp the number of those that fired a second or more late: when the
	// next slot had come as well.
	Slots, CaughtUp int
	// Held is the number of pauses that were confirmed, HeldFor how long they
	// lasted in all, and HeldBack the number of creates that were acknowledged
	// for a queue during its pause. With several shards only the time counts in
	// which one node led them all.
	Held     int
	HeldFor  time.Duration
	HeldBack int
	// CancelledWaiting is the number of tasks that waited when they were
	// cancelled, and CancelledHeld the number of those that a worker held.
	// Stopped is how many of the latter their worker ended as CANCELLED.
	CancelledWaiting, CancelledHeld, Stopped int
	// Keyed is the number of deliveries of tasks with a concurrency key whose lease
	// certainly stood for a time, and Filled the number of those that left their key
	// no room for another task, where its limit is two or more. BackInLine is how
	// often a task of the ordered queue was delivered again while a later one of its
	// key waited.
	Keyed, Filled, BackInLine int
	// Told is the number of tasks whose receiver accepted a callback. ToldLate is
	// how many of them had one that it did not accept, and ToldAgain how many had
	// more than one that it did.
	Told, ToldLate, ToldAgain int
	// Messages is the number of messages with an acknowledged publish, and Repeated
	// how many messages were published more than once. Nobody is the number of
	// acknowledged publishes that reached no subscription, and Unpublished the
	// number of messages of which every publish was refused. Copies is the number
	// of tasks that the acknowledged publishes name.
	Messages, Repeated, Nobody, Unpublished, Copies int
	// Incomplete is the number of messages that were answered publish_incomplete,
	// and Completed how many of them were acknowledged in the end.
	Incomplete, Completed int
	// Subscribed and Unsubscribed are the subscriptions whose creation and whose
	// deletion was acknowledged.
	Subscribed, Unsubscribed int
}

// Summarize tallies the history of a run with the given options.
func Summarize(ops []Op, opt Options) Tally {
	t := Tally{Counts: map[Kind]map[Outcome]int{}, Unknown: map[string]int{}}
	sent := map[string]int{}
	delivered := map[string]int{}
	slots := firedSlots{}
	for i := range ops {
		op := &ops[i]
		if op.Kind == KindFault {
			t.Faults++
			continue
		}
		t.count(op)
		switch {
		case op.Kind == KindCreate:
			t.countCreate(op, sent)
		case op.Kind == KindClaim && op.Outcome == Ack && op.Task != nil:
			t.Deliveries++
			delivered[op.Task.ID]++
		case op.Kind == KindSchedule && op.Schedule != nil:
			slots.add(op)
		}
	}
	t.Resent = moreThanOnce(sent)
	t.Redelivered = moreThanOnce(delivered)
	t.Slots, t.CaughtUp = len(slots), slots.late()
	c := newChecker(ops, FinalState{}, opt)
	for _, held := range c.pauses() {
		t.countPause(held, ops)
	}
	t.countCancels(ops)
	t.countKeys(c)
	t.countCallbacks(ops)
	t.countMessages(c.fanOut(), ops)
	return t
}

func (t *Tally) countPause(held heldPause, ops []Op) {
	t.Held++
	t.HeldFor += held.to.Sub(held.from)
	for i := range ops {
		if op := &ops[i]; op.Kind == KindCreate && op.Outcome == Ack && op.Command == held.command && held.contains(op) {
			t.HeldBack++
		}
	}
}

// firedSlot is a slot of a schedule that created a task.
type firedSlot struct {
	command string
	second  int64
}

// firedSlots says of each slot that fired whether it fired late.
type firedSlots map[firedSlot]bool

// add takes the slots that the read of a schedule names.
func (f firedSlots) add(op *Op) {
	for _, run := range op.Schedule.RecentRuns {
		if run.TaskID != "" {
			f[firedSlot{op.Command, run.Slot.Unix()}] = run.FiredAt.Sub(run.Slot) >= time.Second
		}
	}
	last := firedSlot{op.Command, op.Schedule.LastRunAt.Unix()}
	if _, known := f[last]; !known && op.Schedule.LastTaskID != "" {
		f[last] = false
	}
}

// late counts the slots that fired late.
func (f firedSlots) late() int {
	n := 0
	for _, late := range f {
		if late {
			n++
		}
	}
	return n
}

// countCancels counts the cancelled tasks by where the cancel found them. Only
// a task that a worker held has a cancel request.
func (t *Tally) countCancels(ops []Op) {
	waiting, held := map[string]bool{}, map[string]bool{}
	for i := range ops {
		op := &ops[i]
		if op.Outcome != Ack {
			continue
		}
		switch {
		case op.Kind == KindResult && op.ResultStatus == StatusCancelled:
			t.Stopped++
		case op.Kind == KindCancel && op.Task != nil && op.Task.CancelRequestedAt == "":
			waiting[op.TaskID] = true
		case op.Kind == KindCancel && op.Task != nil:
			held[op.TaskID] = true
		}
	}
	t.CancelledWaiting, t.CancelledHeld = len(waiting), len(held)
}

// countKeys counts what the tasks with a concurrency key did.
func (t *Tally) countKeys(c *checker) {
	for _, holds := range c.keyHolds() {
		t.Keyed += len(holds)
		for i := range holds {
			if others, limit := c.alongside(holds, i); limit > 1 && len(others)+1 >= limit {
				t.Filled++
			}
		}
	}
	for _, line := range c.sequences() {
		for i := range line {
			t.BackInLine += c.returnsBefore(line[i], line[i+1:])
		}
	}
}

// returnsBefore counts how often a task was delivered again while one behind it
// waited.
func (c *checker) returnsBefore(s sequenced, behind []sequenced) int {
	n := 0
	for i, claim := range c.deliveries[s.task.ID] {
		if i > 0 && slices.ContainsFunc(behind, func(later sequenced) bool { return later.waitedDuring(claim) }) {
			n++
		}
	}
	return n
}

// waitedDuring reports whether the task was there before a claim and not handed out
// until after it.
func (s sequenced) waitedDuring(claim *Op) bool {
	return s.answered.Before(claim.Start) && (s.delivered.IsZero() || s.delivered.After(claim.End))
}

func (t *Tally) countCallbacks(ops []Op) {
	accepted, others := map[string]int{}, map[string]bool{}
	for i := range ops {
		switch op := &ops[i]; {
		case op.Kind != KindCallback:
		case op.Outcome == Ack:
			accepted[op.TaskID]++
		default:
			others[op.TaskID] = true
		}
	}
	t.Told, t.ToldAgain = len(accepted), moreThanOnce(accepted)
	for id := range accepted {
		if others[id] {
			t.ToldLate++
		}
	}
}

// countMessages counts what the run did with topics that have subscriptions.
func (t *Tally) countMessages(fan *fanOut, ops []Op) {
	copies := map[string]bool{}
	for _, m := range fan.messages {
		t.countMessage(m, copies)
	}
	t.Copies = len(copies)
	added, removed := map[string]bool{}, map[string]bool{}
	for i := range ops {
		switch op := &ops[i]; {
		case op.Outcome != Ack:
		case op.Kind == KindSubscribe:
			added[queueOf(op.Topic, op.Subscription)] = true
		case op.Kind == KindUnsubscribe:
			removed[queueOf(op.Topic, op.Subscription)] = true
		}
	}
	t.Subscribed, t.Unsubscribed = len(added), len(removed)
}

// countMessage counts one message, and notes the tasks that its acknowledged
// publishes name.
func (t *Tally) countMessage(m *message, copies map[string]bool) {
	acked := m.acknowledged()
	for _, op := range acked {
		if len(op.Published.Tasks) == 0 {
			t.Nobody++
		}
		for _, task := range op.Published.Tasks {
			copies[task.ID] = true
		}
	}
	if len(acked) > 0 {
		t.Messages++
	}
	if len(m.publishes) > 1 {
		t.Repeated++
	}
	if m.refused() {
		t.Unpublished++
	}
	if slices.ContainsFunc(m.publishes, func(op *Op) bool { return op.Error == codePublishIncomplete }) {
		t.Incomplete++
		if len(acked) > 0 {
			t.Completed++
		}
	}
}

// createsWithABatch is the number of creates of a run that cannot have gone by
// without a batch: a producer sends one in about every eighth turn.
const createsWithABatch = 500

// BatchesDidNothing says whether the run shows that the batches are of no use:
// creates came in batches and none of them was acknowledged, or none came in a
// batch in a run that had the time for many. A run of a few seconds can end
// before the first batch, and shows nothing about them.
func (t Tally) BatchesDidNothing() bool {
	if t.Batched > 0 {
		return false
	}
	creates := 0
	for _, n := range t.Counts[KindCreate] {
		creates += n
	}
	return t.InBatches > 0 || creates >= createsWithABatch
}

func (t *Tally) count(op *Op) {
	if t.Counts[op.Kind] == nil {
		t.Counts[op.Kind] = map[Outcome]int{}
	}
	t.Counts[op.Kind][op.Outcome]++
	if op.Outcome == Unknown {
		t.Unknown[fmt.Sprintf("%s %d %s", op.Kind, op.Status, op.Error)]++
	}
}

func (t *Tally) countCreate(op *Op, sent map[string]int) {
	names := op.TaskID != "" || op.IdemKey != ""
	if names {
		sent[op.Logical]++
	}
	if op.Batched {
		t.InBatches++
	}
	if op.Outcome != Ack || op.Task == nil {
		return
	}
	if op.Batched {
		t.Batched++
	}
	if names && op.Task.CreatedAt.Before(op.Start) {
		t.Replayed++
	}
	if op.DedupKey != "" && op.Task.Logical != op.Logical {
		t.Joined++
	}
}

// moreThanOnce counts the keys seen more than once.
func moreThanOnce(seen map[string]int) int {
	n := 0
	for _, times := range seen {
		if times > 1 {
			n++
		}
	}
	return n
}

// String renders the counts on one line per kind and the unknown outcomes
// on one line each, most frequent first.
func (t Tally) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "faults injected: %d\n", t.Faults)
	for _, kind := range []Kind{KindCreate, KindClaim, KindResult, KindNack, KindAbandon, KindHeartbeat, KindCancel, KindSchedule, KindPauseQueue, KindResumeQueue, KindCallback, KindPublish, KindSubscribe, KindUnsubscribe} {
		c := t.Counts[kind]
		if len(c) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%-8s ack %d, rejected %d, not written %d, unknown %d\n", kind, c[Ack], c[Rejected], c[NotWritten], c[Unknown])
	}
	fmt.Fprintf(&b, "creates sent again: %d (%d answered with the task an earlier copy made); joined by deduplication: %d; acknowledged in a batch: %d\n", t.Resent, t.Replayed, t.Joined, t.Batched)
	fmt.Fprintf(&b, "deliveries: %d (%d tasks delivered more than once); schedule slots seen: %d (%d fired a second or more late)\n",
		t.Deliveries, t.Redelivered, t.Slots, t.CaughtUp)
	fmt.Fprintf(&b, "pauses confirmed: %d (%s in all, with %d creates for the paused queue)\n", t.Held, t.HeldFor.Round(time.Millisecond), t.HeldBack)
	fmt.Fprintf(&b, "tasks cancelled while they waited: %d; while a worker held them: %d (%d of them ended by a CANCELLED result)\n", t.CancelledWaiting, t.CancelledHeld, t.Stopped)
	fmt.Fprintf(&b, "deliveries with a concurrency key: %d (%d filled a key with a limit above one); ordered tasks delivered again while a later one waited: %d\n", t.Keyed, t.Filled, t.BackInLine)
	fmt.Fprintf(&b, "tasks whose receiver accepted a callback: %d (%d of them not at the first attempt, %d more than once)\n", t.Told, t.ToldLate, t.ToldAgain)
	fmt.Fprintf(&b, "messages acknowledged: %d; published more than once: %d; refused every time: %d; publishes that reached no subscription: %d\n", t.Messages, t.Repeated, t.Unpublished, t.Nobody)
	fmt.Fprintf(&b, "tasks of messages: %d; messages answered %s: %d (%d of them completed by a repeat); subscriptions added: %d, removed: %d\n",
		t.Copies, codePublishIncomplete, t.Incomplete, t.Completed, t.Subscribed, t.Unsubscribed)
	keys := sortedKeys(t.Unknown)
	sort.SliceStable(keys, func(i, j int) bool { return t.Unknown[keys[i]] > t.Unknown[keys[j]] })
	for _, k := range keys {
		fmt.Fprintf(&b, "  unknown: %4d x %s\n", t.Unknown[k], k)
	}
	return b.String()
}
