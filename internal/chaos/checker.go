package chaos

import (
	"fmt"
	"sort"
	"time"
)

// Options tunes the checker to the run it judges.
type Options struct {
	// LeaseSlack is how much sooner than "claim sent + lease" a lease may
	// seem to end. The server never ends one early, so this only covers the
	// difference between the clocks of two processes.
	LeaseSlack time.Duration
	// ClockSlack is the tolerance when two clock readings taken by
	// different processes on the same machine are compared.
	ClockSlack time.Duration
	// Recovery bounds the time from a fault that leaves a majority running
	// and connected to the next acknowledged create (I6).
	Recovery time.Duration
	// ScheduleCommand is the command of the schedule with the defaults, and
	// CatchUpCommand that of the schedule that fires every slot it missed
	// (catchUp "all"). Empty means the run has no such schedule, and I5 is not
	// checked for it.
	ScheduleCommand string
	CatchUpCommand  string
	// OrderedCommand is the command whose topic delivers the tasks of a
	// concurrency key in order. Empty means the run has none.
	OrderedCommand string
	// Shards is how many shards the cluster has. With more than one, a paused
	// queue is held to deliver nothing only while one node leads them all
	// (KindOneLeader). Zero means one.
	Shards int
}

// DefaultOptions are the tolerances the scenarios use.
func DefaultOptions() Options {
	return Options{
		LeaseSlack: 100 * time.Millisecond,
		ClockSlack: 100 * time.Millisecond,
		Recovery:   15 * time.Second,
	}
}

// Violation is one broken invariant.
type Violation struct {
	// Invariant is I1 to I14, as docs/resilience.md numbers them.
	Invariant string `json:"invariant"`
	// Rule names the check that failed; it is stable across runs.
	Rule string `json:"rule"`
	// Task is the task the violation is about, when it is about one, and
	// Related the other tasks it involves.
	Task    string   `json:"task,omitempty"`
	Related []string `json:"related,omitempty"`
	Detail  string   `json:"detail"`
}

// Tasks returns every task the violation involves.
func (v Violation) Tasks() []string {
	if v.Task == "" {
		return nil
	}
	return append([]string{v.Task}, v.Related...)
}

// String renders the violation on one line.
func (v Violation) String() string {
	if v.Task == "" {
		return fmt.Sprintf("%s %s: %s", v.Invariant, v.Rule, v.Detail)
	}
	return fmt.Sprintf("%s %s: task %s: %s", v.Invariant, v.Rule, v.Task, v.Detail)
}

// Note is something worth a look that breaks no invariant.
type Note struct {
	// Kind names what was seen; it is stable across runs.
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// The kinds of note.
const (
	// NoteStaleCounter: a queue counter counts tasks that are all finished.
	NoteStaleCounter = "stale-counter"
)

// String renders the note on one line.
func (n Note) String() string { return n.Kind + ": " + n.Detail }

// Report is the verdict on one run.
type Report struct {
	Violations []Violation `json:"violations"`
	Notes      []Note      `json:"notes,omitempty"`
}

// OK reports whether the run broke no invariant.
func (r Report) OK() bool { return len(r.Violations) == 0 }

// Check judges a run: ops is everything the clients and the nemesis did,
// final is what every node holds after the faults healed and the queues
// drained. It reads nothing else, so the same inputs give the same report.
func Check(ops []Op, final FinalState, opt Options) Report {
	c := newChecker(ops, final, opt)
	c.checkAcknowledged() // I1
	c.checkLeases()       // I2
	c.checkIdempotency()  // I3
	c.checkDedup()        // I4
	c.checkSchedules()    // I5
	c.checkProgress()     // I6
	c.checkConvergence()  // I7
	c.checkForwardReads() // I8
	c.checkFailures()     // I9
	c.checkPauses()       // I10
	c.checkCancels()      // I11
	c.checkKeys()         // I12
	c.checkCallbacks()    // I13
	c.checkFanOut()       // I14
	return Report{Violations: c.out, Notes: c.notes}
}

// checker holds a run indexed by task and by delivery.
type checker struct {
	opt   Options
	final FinalState
	ops   []Op

	// acked maps a task to the first acknowledged create that returned it.
	acked map[string]*Op
	// deliveries maps a task to its acknowledged claims, oldest first.
	deliveries map[string][]*Op
	// claim maps a delivery to its claim.
	claim map[string]*Op
	// followups maps a delivery to the results, nacks, abandons and
	// heartbeats sent for it.
	followups map[string][]*Op
	// sentFor maps a task to the same operations, whatever their delivery. It
	// has those of a delivery whose claim the history does not have as well: a
	// restore takes the claims that the lost cluster answered away, and their
	// workers go on.
	sentFor map[string][]*Op
	// results maps a task to every result submitted for it.
	results map[string][]*Op
	// cancels maps a task to every cancel sent for it.
	cancels map[string][]*Op
	// callbacks maps a task to every callback its receiver got. Those that are in
	// doubt are not among them: maybeTold has their tasks.
	callbacks map[string][]*Op
	maybeTold map[string]bool
	// views maps a task to every view of it: create, claim and cancel
	// answers, then one per node of the final state.
	views map[string][]Task
	// fan is what the run did with topics that have subscriptions, once somebody
	// has asked for it.
	fan *fanOut

	out   []Violation
	notes []Note
}

func newChecker(ops []Op, final FinalState, opt Options) *checker {
	c := &checker{
		opt: opt, final: final, ops: ops,
		acked:      map[string]*Op{},
		deliveries: map[string][]*Op{},
		claim:      map[string]*Op{},
		followups:  map[string][]*Op{},
		sentFor:    map[string][]*Op{},
		results:    map[string][]*Op{},
		cancels:    map[string][]*Op{},
		callbacks:  map[string][]*Op{},
		maybeTold:  map[string]bool{},
		views:      map[string][]Task{},
	}
	for i := range ops {
		c.index(&ops[i])
	}
	for _, ds := range c.deliveries {
		sort.SliceStable(ds, func(i, j int) bool { return ds[i].Start.Before(ds[j].Start) })
	}
	for _, n := range final.Nodes {
		for id, t := range n.Tasks {
			c.views[id] = append(c.views[id], t)
		}
	}
	return c
}

func (c *checker) index(op *Op) {
	switch op.Kind {
	case KindCreate:
		c.indexCreate(op)
	case KindClaim:
		c.indexClaim(op)
	case KindResult:
		c.results[op.TaskID] = append(c.results[op.TaskID], op)
		c.followups[op.Delivery] = append(c.followups[op.Delivery], op)
		c.sentFor[op.TaskID] = append(c.sentFor[op.TaskID], op)
	case KindNack, KindAbandon, KindHeartbeat:
		c.followups[op.Delivery] = append(c.followups[op.Delivery], op)
		c.sentFor[op.TaskID] = append(c.sentFor[op.TaskID], op)
	case KindCancel:
		c.indexCancel(op)
	case KindCallback:
		if op.InDoubt {
			c.maybeTold[op.TaskID] = true
			return
		}
		c.callbacks[op.TaskID] = append(c.callbacks[op.TaskID], op)
	case KindSchedule, KindPauseQueue, KindResumeQueue, KindFault, KindOneLeader, KindPublish, KindSubscribe, KindUnsubscribe, KindRefusal, KindStream:
	}
}

func (c *checker) indexCreate(op *Op) {
	if op.Outcome != Ack || op.Task == nil {
		return
	}
	c.views[op.Task.ID] = append(c.views[op.Task.ID], *op.Task)
	if c.acked[op.Task.ID] == nil {
		c.acked[op.Task.ID] = op
	}
}

func (c *checker) indexClaim(op *Op) {
	if op.Outcome != Ack || op.Task == nil {
		return
	}
	c.views[op.Task.ID] = append(c.views[op.Task.ID], *op.Task)
	c.deliveries[op.Task.ID] = append(c.deliveries[op.Task.ID], op)
	c.claim[op.Delivery] = op
}

func (c *checker) indexCancel(op *Op) {
	c.cancels[op.TaskID] = append(c.cancels[op.TaskID], op)
	if op.Outcome == Ack && op.Task != nil {
		c.views[op.Task.ID] = append(c.views[op.Task.ID], *op.Task)
	}
}

func (c *checker) fail(invariant, rule, task, format string, args ...any) {
	c.out = append(c.out, Violation{Invariant: invariant, Rule: rule, Task: task, Detail: fmt.Sprintf(format, args...)})
}

func (c *checker) note(kind, format string, args ...any) {
	c.notes = append(c.notes, Note{Kind: kind, Detail: fmt.Sprintf(format, args...)})
}

// taskIDs returns every task the run knows, sorted, so reports are stable.
func (c *checker) taskIDs() []string {
	ids := make([]string, 0, len(c.views))
	for id := range c.views {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// leaseFloor is the earliest moment the lease of a delivery can end by
// itself: the claim was sent at Start, and the server granted LeaseSeconds
// from some later instant, rounded up to a whole second. A heartbeat asks for
// as many seconds again, so it only moves the end away.
func (c *checker) leaseFloor(claim *Op) time.Time {
	return claim.Start.Add(time.Duration(claim.LeaseSeconds)*time.Second - c.opt.LeaseSlack)
}

// releasedBefore reports whether the worker of a delivery may have given the
// task back or finished it before t: it sent a result, nack or abandon for
// the task before t and the server did not refuse it. A heartbeat gives
// nothing back.
//
// The server knows a worker by its name and not by its delivery. A worker that gets
// the same task again can so end its new delivery with the late answer to an old one.
func (c *checker) releasedBefore(claim *Op, t time.Time) bool {
	for _, op := range c.sentFor[claim.Task.ID] {
		if op.Delivery != claim.Delivery && (op.Worker != claim.Worker || op.Outcome == Ack && !op.End.After(claim.Start)) {
			continue
		}
		if op.Kind != KindHeartbeat && !op.Outcome.refused() && op.Start.Before(t) {
			return true
		}
	}
	return false
}

// heldThrough reports whether a delivery certainly held its lease for the
// whole of [from, to]: its claim was acknowledged before from, its lease
// cannot have expired by to, and its worker gave nothing back before to.
func (c *checker) heldThrough(claim *Op, from, to time.Time) bool {
	until := later(c.leaseFloor(claim), c.renewedUntil(claim.Delivery, from))
	return !claim.End.After(from) && !to.After(until) && !c.releasedBefore(claim, to)
}

func terminal(status string) bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCancelled
}

func stamp(t time.Time) string { return t.UTC().Format("15:04:05.000") }
