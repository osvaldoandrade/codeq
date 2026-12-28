package chaos

import (
	"fmt"
	"testing"
	"time"
)

const (
	cmdMain    = "chaos-main"
	cmdDedup   = "chaos-dedup"
	cmdTick    = "chaos-tick"
	cmdCatchUp = "chaos-catch-up"

	lease = 3
)

var epoch = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// at is epoch plus ms milliseconds.
func at(ms int) time.Time { return epoch.Add(time.Duration(ms) * time.Millisecond) }

// run is a hand-written history with the final state it leads to. Every
// node holds the same state unless a test changes one.
type run struct {
	ops   []Op
	final FinalState
}

func (r *run) add(op Op) *run {
	op.Seq = len(r.ops) + 1
	r.ops = append(r.ops, op)
	return r
}

// task is a view of a task; created is its creation time in ms.
func task(id, cmd, logical string, created int) Task {
	return Task{ID: id, Command: cmd, Logical: logical, Status: StatusPending, MaxAttempts: 100, CreatedAt: at(created), UpdatedAt: at(created)}
}

func (r *run) create(start, end int, outcome Outcome, op Op, answer *Task) *run {
	op.Kind, op.Client, op.Node = KindCreate, "producer-1", "n2"
	op.Start, op.End, op.Outcome, op.Task = at(start), at(end), outcome, answer
	if op.Command == "" {
		op.Command = cmdMain
	}
	return r.add(op)
}

// claim records an acknowledged claim that returned t with the given number
// of attempts, as the server stamps it.
func (r *run) claim(start, end int, worker, delivery string, t Task, attempts int) *run {
	t.Status, t.WorkerID, t.Attempts, t.UpdatedAt = StatusInProgress, worker, attempts, at((start+end)/2)
	return r.add(Op{
		Kind: KindClaim, Client: worker, Node: "n3", Start: at(start), End: at(end), Outcome: Ack,
		Worker: worker, LeaseSeconds: lease, Delivery: delivery, Task: &t,
	})
}

func (r *run) followup(kind Kind, start, end int, outcome Outcome, worker, delivery, taskID string) *run {
	return r.add(Op{
		Kind: kind, Client: worker, Node: "n1", Start: at(start), End: at(end), Outcome: outcome,
		Worker: worker, Delivery: delivery, TaskID: taskID,
	})
}

func (r *run) result(start, end int, outcome Outcome, worker, delivery, taskID, status, token string) *run {
	r.followup(KindResult, start, end, outcome, worker, delivery, taskID)
	last := &r.ops[len(r.ops)-1]
	last.ResultStatus, last.Token = status, token
	return r
}

// worked has w1 claim a task and complete it.
func (r *run) worked(start int, t Task) *run {
	r.claim(start, start+2, "w1", "d-"+t.ID, t, 1)
	r.result(start+3, start+5, Ack, "w1", "d-"+t.ID, t.ID, StatusCompleted, "tok-"+t.ID)
	return r.finish(t, StatusCompleted, 1, "tok-"+t.ID)
}

func (r *run) fault(start, end int, name, target string) *run {
	return r.add(Op{Kind: KindFault, Client: "nemesis", Start: at(start), End: at(end), Fault: name, Target: target, ExpectProgress: true})
}

// fired records a read of the schedule with the defaults: the slot (in whole
// seconds after epoch) it fired last and the task it enqueued for it.
func (r *run) fired(start, slotSecond int, taskID string) *run {
	return r.read(start, cmdTick, ScheduleView{LastRunAt: at(slotSecond * 1000), LastTaskID: taskID, NextRunAt: at((slotSecond + 1) * 1000)})
}

// caughtUp records a read of the schedule that fires every slot. tasks are the
// ones of its slots from second 1 on, and its history has them all.
func (r *run) caughtUp(start int, tasks ...Task) *run {
	view := ScheduleView{NextRunAt: at((len(tasks) + 1) * 1000)}
	for i := len(tasks); i > 0; i-- {
		view.RecentRuns = append(view.RecentRuns, SlotRun{Slot: at(i * 1000), FiredAt: tasks[i-1].CreatedAt, TaskID: tasks[i-1].ID, Outcome: "fired"})
	}
	view.LastRunAt, view.LastTaskID = view.RecentRuns[0].Slot, view.RecentRuns[0].TaskID
	return r.read(start, cmdCatchUp, view)
}

func (r *run) read(start int, command string, view ScheduleView) *run {
	return r.add(Op{
		Kind: KindSchedule, Client: "schedule", Node: "n2", Start: at(start), End: at(start + 5), Outcome: Ack,
		Command: command, Schedule: &view,
	})
}

// pauseQueue records a request to pause a queue that was answered with a pause
// since began.
func (r *run) pauseQueue(start, end int, command string, began int) *run {
	since := at(began)
	return r.add(Op{Kind: KindPauseQueue, Client: "operator", Node: "n1", Start: at(start), End: at(end), Outcome: Ack, Command: command, PausedAt: &since})
}

func (r *run) resumeQueue(start, end int, outcome Outcome, command string) *run {
	return r.add(Op{Kind: KindResumeQueue, Client: "operator", Node: "n2", Start: at(start), End: at(end), Outcome: outcome, Command: command})
}

// oneLeader records a time in which n1 led every shard.
func (r *run) oneLeader(from, to int) *run {
	return r.add(Op{Kind: KindOneLeader, Client: "nemesis", Node: "n1", Start: at(from), End: at(to)})
}

// finish sets the final state of a task on every node.
func (r *run) finish(t Task, status string, attempts int, token string) *run {
	t.Status, t.Attempts, t.UpdatedAt = status, attempts, at(20_000)
	for i := range r.final.Nodes {
		r.final.Nodes[i].Tasks[t.ID] = t
		if token != "" {
			r.final.Nodes[i].Results[t.ID] = Result{Status: status, Token: token}
		}
	}
	return r
}

// lose removes a task from every node and from what the clients saw of it. The
// schedule that created it still says so.
func (r *run) lose(id string) *run {
	kept := make([]Op, 0, len(r.ops))
	for _, op := range r.ops {
		if op.TaskID != id && (op.Task == nil || op.Task.ID != id) {
			kept = append(kept, op)
		}
	}
	r.ops = kept
	r.eachNode(func(n *NodeState) {
		delete(n.Tasks, id)
		delete(n.Results, id)
	})
	return r
}

// eachNode applies change to the final state of every node.
func (r *run) eachNode(change func(n *NodeState)) {
	for i := range r.final.Nodes {
		change(&r.final.Nodes[i])
	}
}

func newRun() *run {
	r := &run{}
	for _, name := range []string{"n1", "n2", "n3"} {
		r.final.Nodes = append(r.final.Nodes, NodeState{
			Node:    name,
			Tasks:   map[string]Task{},
			Results: map[string]Result{},
			Queues:  map[string]QueueStats{cmdMain: {DLQ: 1}, cmdDedup: {}, cmdTick: {}, cmdCatchUp: {}},
		})
	}
	return r
}

// Tasks of the valid run.
var (
	taskNamed  = task("t-a", cmdMain, "a", 215)
	taskIdem   = task("u-b", cmdMain, "b", 410)
	taskNacked = task("u-c", cmdMain, "c", 710)
	taskLapsed = task("u-d", cmdMain, "d", 1210)
	taskPoison = func() Task { t := task("u-e", cmdMain, "e", 1410); t.MaxAttempts = 3; return t }()
	taskFailed = task("u-f", cmdMain, "f", 1710)
	taskDedup1 = func() Task { t := task("u-g", cmdDedup, "g", 2010); t.DedupKey = "k"; return t }()
	taskDedup2 = func() Task { t := task("u-i", cmdDedup, "i", 2210); t.DedupKey = "k"; return t }()
	taskHeld   = task("u-w", cmdMain, "w", 6710)
	taskProbe  = task("u-p", cmdMain, "p", 8110)
	taskTick1  = task("s-1", cmdTick, "", 1050)
	taskTick2  = task("s-2", cmdTick, "", 2040)
	taskTick3  = task("s-3", cmdTick, "", 9100)
)

// catchUpTasks are the tasks of the schedule that fires every slot, c-1 for the
// slot of second 1 and so on. The slots of seconds 3 to 8 came while the
// cluster had no leader, so the next leader created their tasks at once.
func catchUpTasks() []Task {
	var tasks []Task
	for i, created := range []int{1040, 2030, 8060, 8070, 8080, 8090, 8100, 8110, 9080} {
		tasks = append(tasks, task(fmt.Sprintf("c-%d", i+1), cmdCatchUp, "", created))
	}
	return tasks
}

// validRun is a run that breaks no invariant. It contains, once each: a
// named create retried after an unknown outcome, an idempotent create sent
// twice, a nack, a lease that expires with a late result from the worker
// that lost it, a poison task that is dead-lettered, a failure reported by a
// worker, a deduplicated create that joins a waiting task and one that
// follows its claim, a queue that is paused and resumed while a task waits, a
// schedule that skips slots during a fault, another one that makes up for them,
// and two faults each followed by an acknowledged write.
func validRun() *run {
	r := newRun()
	r.fault(100, 110, "kill", "n1")

	// A create that names its task: the first attempt times out but was
	// applied, the retry is answered with the same task.
	r.create(200, 3200, Unknown, Op{Logical: "a", TaskID: "t-a"}, nil)
	r.create(3250, 3270, Ack, Op{Logical: "a", TaskID: "t-a"}, &taskNamed)
	r.claim(3300, 3320, "w1", "d1", taskNamed, 1)
	r.result(3400, 3420, Ack, "w1", "d1", "t-a", StatusCompleted, "tok-a")
	r.finish(taskNamed, StatusCompleted, 1, "tok-a")

	// An idempotency key sent twice.
	r.create(400, 420, Ack, Op{Logical: "b", IdemKey: "i-b"}, &taskIdem)
	r.create(450, 470, Ack, Op{Logical: "b", IdemKey: "i-b"}, &taskIdem)
	r.claim(500, 520, "w2", "d2", taskIdem, 1)
	r.result(600, 620, Ack, "w2", "d2", "u-b", StatusCompleted, "tok-b")
	r.finish(taskIdem, StatusCompleted, 1, "tok-b")

	// A nack hands the task to another worker.
	r.create(700, 720, Ack, Op{Logical: "c"}, &taskNacked)
	r.claim(800, 820, "w1", "d3", taskNacked, 1)
	r.followup(KindNack, 900, 920, Ack, "w1", "d3", "u-c")
	r.claim(1000, 1020, "w2", "d4", taskNacked, 3)
	r.result(1100, 1120, Ack, "w2", "d4", "u-c", StatusCompleted, "tok-c")
	r.finish(taskNacked, StatusCompleted, 3, "tok-c")

	// A worker stops answering. Its lease expires, another worker gets the
	// task, and the late result of the first is refused.
	r.create(1200, 1220, Ack, Op{Logical: "d"}, &taskLapsed)
	r.claim(1300, 1320, "w1", "d5", taskLapsed, 1)
	r.claim(6000, 6020, "w2", "d6", taskLapsed, 3)
	r.result(6100, 6120, Rejected, "w1", "d5", "u-d", StatusCompleted, "tok-d-late")
	r.result(6200, 6220, Ack, "w2", "d6", "u-d", StatusCompleted, "tok-d")
	r.finish(taskLapsed, StatusCompleted, 3, "tok-d")

	// A poison task runs out of attempts and is dead-lettered.
	r.create(1400, 1420, Ack, Op{Logical: "e"}, &taskPoison)
	r.claim(1500, 1520, "w1", "d7", taskPoison, 1)
	r.followup(KindNack, 1530, 1550, Ack, "w1", "d7", "u-e")
	r.claim(1600, 1620, "w2", "d8", taskPoison, 3)
	r.followup(KindNack, 1630, 1650, Ack, "w2", "d8", "u-e")
	r.finish(taskPoison, StatusFailed, 4, "")
	r.eachNode(func(n *NodeState) {
		t := n.Tasks["u-e"]
		t.Location = "DLQ_SET"
		n.Tasks["u-e"] = t
	})

	// A worker reports a failure.
	r.create(1700, 1720, Ack, Op{Logical: "f"}, &taskFailed)
	r.claim(1800, 1820, "w1", "d9", taskFailed, 1)
	r.result(1900, 1920, Ack, "w1", "d9", "u-f", StatusFailed, "tok-f")
	r.finish(taskFailed, StatusFailed, 1, "tok-f")

	// Deduplication: the second create joins the waiting task; the third
	// comes after the claim and makes a new one.
	r.create(2000, 2020, Ack, Op{Logical: "g", DedupKey: "k", Command: cmdDedup}, &taskDedup1)
	r.create(2030, 2050, Ack, Op{Logical: "h", DedupKey: "k", Command: cmdDedup}, &taskDedup1)
	r.claim(2100, 2120, "w1", "d10", taskDedup1, 1)
	r.create(2200, 2220, Ack, Op{Logical: "i", DedupKey: "k", Command: cmdDedup}, &taskDedup2)
	r.result(2300, 2320, Ack, "w1", "d10", "u-g", StatusCompleted, "tok-g")
	r.claim(2400, 2420, "w2", "d11", taskDedup2, 1)
	r.result(2500, 2520, Ack, "w2", "d11", "u-i", StatusCompleted, "tok-i")
	r.finish(taskDedup1, StatusCompleted, 1, "tok-g")
	r.finish(taskDedup2, StatusCompleted, 1, "tok-i")

	// An operator pauses a queue, confirms the pause and resumes the queue. The
	// task that is created meanwhile waits.
	r.pauseQueue(6500, 6520, cmdMain, 6510)
	r.create(6700, 6720, Ack, Op{Logical: "w"}, &taskHeld)
	r.pauseQueue(7500, 7520, cmdMain, 6510)
	r.resumeQueue(7530, 7550, Ack, cmdMain)
	r.claim(7560, 7580, "w1", "d16", taskHeld, 1)
	r.result(7600, 7620, Ack, "w1", "d16", "u-w", StatusCompleted, "tok-w")
	r.finish(taskHeld, StatusCompleted, 1, "tok-w")

	// The schedule fires the slots of seconds 1 and 2, nothing while the
	// cluster has no leader, and the slot of second 9 after the heal.
	r.claim(1150, 1170, "w1", "d12", taskTick1, 1)
	r.result(1180, 1195, Ack, "w1", "d12", "s-1", StatusCompleted, "tok-s1")
	r.fired(1500, 1, "s-1")
	r.claim(2150, 2170, "w2", "d13", taskTick2, 1)
	r.result(2180, 2195, Ack, "w2", "d13", "s-2", StatusCompleted, "tok-s2")
	r.fired(2600, 2, "s-2")
	r.fault(8000, 8010, FaultFinalHeal, "")
	r.create(8100, 8120, Ack, Op{Logical: "p"}, &taskProbe)
	r.claim(8200, 8220, "w2", "d15", taskProbe, 1)
	r.result(8300, 8320, Ack, "w2", "d15", "u-p", StatusCompleted, "tok-p")
	r.finish(taskProbe, StatusCompleted, 1, "tok-p")
	r.claim(9200, 9220, "w1", "d14", taskTick3, 1)
	r.result(9300, 9320, Ack, "w1", "d14", "s-3", StatusCompleted, "tok-s3")
	r.fired(9400, 9, "s-3")
	r.finish(taskTick1, StatusCompleted, 1, "tok-s1")
	r.finish(taskTick2, StatusCompleted, 1, "tok-s2")
	r.finish(taskTick3, StatusCompleted, 1, "tok-s3")

	// The other schedule fires the slots of seconds 1 and 2 in time and, after
	// the heal, the six of the fault at once and the one of second 9. The node
	// that returns it with slot 8 still returns the first schedule with slot 2.
	tasks := catchUpTasks()
	for i, t := range tasks {
		r.worked(9500+10*i, t)
	}
	r.caughtUp(1600, tasks[:1]...)
	r.caughtUp(2700, tasks[:2]...)
	r.caughtUp(8200, tasks[:8]...)
	r.fired(8300, 2, "s-2")
	r.caughtUp(9450, tasks...)
	return r
}

// bothSchedules are the options of a run with the schedules of validRun.
func bothSchedules() Options {
	opt := DefaultOptions()
	opt.ScheduleCommand, opt.CatchUpCommand = cmdTick, cmdCatchUp
	return opt
}

func checkRun(r *run) Report { return Check(r.ops, r.final, bothSchedules()) }

// wantViolation fails unless the report holds the given rule, and only
// rules of the listed invariants: a broken run may break a neighboring rule
// of the same invariant, never an unrelated one.
func wantViolation(t *testing.T, rep Report, invariant, rule string, alsoAllowed ...string) {
	t.Helper()
	found := false
	allowed := map[string]bool{invariant: true}
	for _, inv := range alsoAllowed {
		allowed[inv] = true
	}
	for _, v := range rep.Violations {
		if v.Invariant == invariant && v.Rule == rule {
			found = true
		}
		if !allowed[v.Invariant] {
			t.Errorf("unrelated violation: %s", v)
		}
	}
	if !found {
		t.Fatalf("want %s %s, got %d violations: %v", invariant, rule, len(rep.Violations), rep.Violations)
	}
}
