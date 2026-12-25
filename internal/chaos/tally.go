package chaos

import (
	"fmt"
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
	// Deliveries is the number of claims that returned a task, and
	// Redelivered the number of tasks more than one claim returned.
	Deliveries, Redelivered int
	// Slots is the number of slots the schedules were seen to have fired, and
	// CaughtUp the number of those that fired a second or more late: when the
	// next slot had come as well.
	Slots, CaughtUp int
	// Held is the number of pauses that were confirmed, HeldFor how long they
	// lasted in all, and HeldBack the number of creates that were acknowledged
	// for a queue during its pause.
	Held     int
	HeldFor  time.Duration
	HeldBack int
	// CancelledWaiting is the number of tasks that waited when they were
	// cancelled, and CancelledHeld the number of those that a worker held.
	// Stopped is how many of the latter their worker ended as CANCELLED.
	CancelledWaiting, CancelledHeld, Stopped int
}

// Summarize tallies a history.
func Summarize(ops []Op) Tally {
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
	for _, held := range heldPauses(ops) {
		t.countPause(held, ops)
	}
	t.countCancels(ops)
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
	if op.Outcome != Ack || op.Task == nil {
		return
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
	for _, kind := range []Kind{KindCreate, KindClaim, KindResult, KindNack, KindAbandon, KindHeartbeat, KindCancel, KindSchedule, KindPauseQueue, KindResumeQueue} {
		c := t.Counts[kind]
		if len(c) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%-8s ack %d, rejected %d, not written %d, unknown %d\n", kind, c[Ack], c[Rejected], c[NotWritten], c[Unknown])
	}
	fmt.Fprintf(&b, "creates sent again: %d (%d answered with the task an earlier copy made); joined by deduplication: %d\n", t.Resent, t.Replayed, t.Joined)
	fmt.Fprintf(&b, "deliveries: %d (%d tasks delivered more than once); schedule slots seen: %d (%d fired a second or more late)\n",
		t.Deliveries, t.Redelivered, t.Slots, t.CaughtUp)
	fmt.Fprintf(&b, "pauses confirmed: %d (%s in all, with %d creates for the paused queue)\n", t.Held, t.HeldFor.Round(time.Millisecond), t.HeldBack)
	fmt.Fprintf(&b, "tasks cancelled while they waited: %d; while a worker held them: %d (%d of them ended by a CANCELLED result)\n", t.CancelledWaiting, t.CancelledHeld, t.Stopped)
	keys := sortedKeys(t.Unknown)
	sort.SliceStable(keys, func(i, j int) bool { return t.Unknown[keys[i]] > t.Unknown[keys[j]] })
	for _, k := range keys {
		fmt.Fprintf(&b, "  unknown: %4d x %s\n", t.Unknown[k], k)
	}
	return b.String()
}
