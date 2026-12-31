package chaos

import (
	"slices"
	"strings"
	"testing"
)

const (
	cmdKeyed   = "chaos-keyed"
	cmdOrdered = "chaos-ordered"
)

// keyed is a task of a concurrency key with a limit.
func keyed(id, cmd, key string, limit, created int) Task {
	t := task(id, cmd, id, created)
	t.ConcurrencyKey, t.ConcurrencyLimit = key, limit
	return t
}

// Tasks of the run with concurrency keys.
var (
	taskShared1 = keyed("k-1", cmdKeyed, "a", 2, 10_010)
	taskShared2 = keyed("k-2", cmdKeyed, "a", 2, 10_030)
	taskShared3 = keyed("k-3", cmdKeyed, "a", 2, 10_050)
	taskOther   = keyed("k-4", cmdKeyed, "b", 2, 10_070)

	taskFirst  = keyed("o-1", cmdOrdered, "a", 0, 11_010)
	taskSecond = keyed("o-2", cmdOrdered, "a", 0, 11_030)
	taskThird  = keyed("o-3", cmdOrdered, "a", 0, 11_130)
)

// keyedRun is the valid run with tasks that have concurrency keys. It breaks no
// invariant either.
func keyedRun() *run {
	r := validRun()

	// Three tasks share a key with a limit of two, and all of them are asked for at
	// once. The third one starts when the first one has ended. Another key takes no
	// notice.
	r.create(10_000, 10_020, Ack, Op{Logical: "k-1", Command: cmdKeyed}, &taskShared1)
	r.create(10_021, 10_040, Ack, Op{Logical: "k-2", Command: cmdKeyed}, &taskShared2)
	r.create(10_041, 10_060, Ack, Op{Logical: "k-3", Command: cmdKeyed}, &taskShared3)
	r.create(10_061, 10_080, Ack, Op{Logical: "k-4", Command: cmdKeyed}, &taskOther)
	r.claim(10_100, 10_120, "w1", "d30", taskShared1, 1)
	r.claim(10_100, 10_121, "w2", "d31", taskShared2, 1)
	r.claim(10_100, 10_122, "w3", "d32", taskOther, 1)
	r.claim(10_100, 10_310, "w4", "d33", taskShared3, 1)
	r.result(10_300, 10_320, Ack, "w1", "d30", "k-1", StatusCompleted, "tok-k1")
	r.result(10_400, 10_420, Ack, "w2", "d31", "k-2", StatusCompleted, "tok-k2")
	r.result(10_400, 10_420, Ack, "w3", "d32", "k-4", StatusCompleted, "tok-k4")
	r.result(10_400, 10_420, Ack, "w4", "d33", "k-3", StatusCompleted, "tok-k3")
	for _, t := range []Task{taskShared1, taskShared2, taskShared3, taskOther} {
		r.finish(t, StatusCompleted, 1, "tok-"+strings.ReplaceAll(t.ID, "-", ""))
	}

	// The first task of an ordered key is given back twice, by a nack and by a
	// worker that stops. The second one waits all that time.
	r.create(11_000, 11_020, Ack, Op{Logical: "o-1", Command: cmdOrdered}, &taskFirst)
	r.create(11_021, 11_040, Ack, Op{Logical: "o-2", Command: cmdOrdered}, &taskSecond)
	r.claim(11_100, 11_120, "w1", "d34", taskFirst, 1)
	r.create(11_121, 11_140, Ack, Op{Logical: "o-3", Command: cmdOrdered}, &taskThird)
	r.followup(KindNack, 11_200, 11_220, Ack, "w1", "d34", "o-1")
	r.claim(11_200, 11_215, "w2", "d35", taskFirst, 2)
	r.claim(15_000, 15_020, "w1", "d36", taskFirst, 3)
	r.heartbeat(15_100, 15_120, "w1", "d36", "o-1", false)
	r.result(15_200, 15_220, Ack, "w1", "d36", "o-1", StatusCompleted, "tok-o1")
	r.claim(14_900, 15_215, "w3", "d37", taskSecond, 1)
	r.result(15_300, 15_320, Ack, "w3", "d37", "o-2", StatusCompleted, "tok-o2")
	r.claim(15_100, 15_315, "w4", "d38", taskThird, 1)
	r.result(15_400, 15_420, Ack, "w4", "d38", "o-3", StatusCompleted, "tok-o3")
	r.finish(taskFirst, StatusCompleted, 3, "tok-o1")
	r.finish(taskSecond, StatusCompleted, 1, "tok-o2")
	r.finish(taskThird, StatusCompleted, 1, "tok-o3")
	return r
}

// changeTasks changes what the server returned for the tasks of a command.
func (r *run) changeTasks(cmd string, change func(t *Task)) {
	for i := range r.ops {
		if op := &r.ops[i]; op.Task != nil && op.Task.Command == cmd {
			changed := *op.Task // the original belongs to every run
			change(&changed)
			op.Task = &changed
		}
	}
}

func checkKeyedRun(r *run) Report {
	opt := bothSchedules()
	opt.OrderedCommand = cmdOrdered
	return Check(r.ops, r.final, opt)
}

// theViolation returns the only violation of a report, which has the given rule
// of I12.
func theViolation(t *testing.T, rep Report, rule string) Violation {
	t.Helper()
	wantViolation(t, rep, i12, rule)
	if len(rep.Violations) != 1 {
		t.Fatalf("want the one violation, got %v", rep.Violations)
	}
	return rep.Violations[0]
}

func TestCheck_KeysThatHoldBreakNothing(t *testing.T) {
	if rep := checkKeyedRun(keyedRun()); !rep.OK() || len(rep.Notes) != 0 {
		t.Fatalf("a valid run was rejected: %v %v", rep.Violations, rep.Notes)
	}
}

// The third task of a key with a limit of two is handed out while the first two
// are in progress, to a claim that ran beside theirs.
func TestCheck_I12_KeyOverItsLimit(t *testing.T) {
	r := keyedRun()
	r.op(KindResult, 10_300).Start = at(10_315) // its claim was answered at 10,310
	v := theViolation(t, checkKeyedRun(r), "key-over-its-limit")
	if v.Task != "k-3" || !slices.Equal(v.Related, []string{"k-1", "k-2"}) || !strings.Contains(v.Detail, "limit is 2") {
		t.Fatalf("the violation says too little: %+v", v)
	}
}

// A restore takes the claims that the lost cluster answered out of the history, and
// their workers go on. The result of such a delivery ends a later lease of the same
// worker for the task, as every late result does, and the next task of the key may
// start then.
func TestCheck_I12_AResultOfADeliveryThatIsGoneEndsTheLease(t *testing.T) {
	r := keyedRun()
	r.op(KindResult, 15_200).Delivery = "d-gone" // w1 holds o-1 as d36, and o-2 is answered at 15,215
	if rep := checkKeyedRun(r); !rep.OK() {
		t.Fatalf("reported although the task had ended: %v", rep.Violations)
	}
	// A result of another worker ends nothing, whatever its delivery.
	r = keyedRun()
	late := r.op(KindResult, 15_200)
	late.Delivery, late.Worker = "d-gone", "w9"
	theViolation(t, checkKeyedRun(r), "key-over-its-limit")
}

// Only a lease that certainly stood counts. The worker of the first task may have
// given it back with a request whose answer is lost, or its lease may have run
// out.
func TestCheck_I12_LimitCountsOnlyCertainLeases(t *testing.T) {
	for name, change := range map[string]func(r *run){
		"a nack nobody knows about": func(r *run) {
			r.op(KindResult, 10_300).Start = at(10_315)
			r.followup(KindNack, 10_200, 10_290, Unknown, "w1", "d30", "k-1")
		},
		"a lease that may have run out": func(r *run) {
			claim := r.op(KindClaim, 10_100)
			claim.Start = at(7300)
			r.op(KindResult, 10_300).Start = at(10_315)
		},
	} {
		r := keyedRun()
		change(r)
		if rep := checkKeyedRun(r); !rep.OK() {
			t.Errorf("%s: reported although the key may have had room: %v", name, rep.Violations)
		}
	}
	// A refusal gives nothing back, and neither does a heartbeat.
	for _, kind := range []Kind{KindNack, KindHeartbeat} {
		r := keyedRun()
		r.op(KindResult, 10_300).Start = at(10_315)
		outcome := map[Kind]Outcome{KindNack: NotWritten, KindHeartbeat: Ack}[kind]
		r.followup(kind, 10_200, 10_290, outcome, "w1", "d30", "k-1")
		theViolation(t, checkKeyedRun(r), "key-over-its-limit")
	}
}

// The server knows a worker by its name, and not which delivery it means. So a result
// that comes late for an earlier delivery ends a later one of the same worker, and the
// key has room from then on.
func TestCheck_I12_ALateResultMakesRoom(t *testing.T) {
	// A worker lets its lease run out and w1 gets the task at 15,020. Then the result
	// of the first one arrives, and the next task of the key is handed out.
	late := func(worker string, outcome Outcome) *run {
		r := keyedRun()
		lost, beat := r.op(KindClaim, 11_200), r.op(KindHeartbeat, 15_100)
		lost.Worker, lost.Task.WorkerID = worker, worker
		beat.Start, beat.End = at(15_030), at(15_040)
		r.result(15_050, 15_070, outcome, worker, "d35", "o-1", StatusCompleted, "tok-late")
		r.op(KindClaim, 14_900).End = at(15_100)
		return r
	}
	r := late("w1", Ack)
	r.op(KindResult, 15_200).Outcome = Rejected
	r.finish(taskFirst, StatusCompleted, 3, "tok-late")
	if rep := checkKeyedRun(r); !rep.OK() {
		t.Errorf("reported although the first task had ended: %v", rep.Violations)
	}
	// A refused result ends nothing, and neither does one of another worker. The nack
	// of the first delivery, which w1 had too, was over long before the last claim.
	wantViolation(t, checkKeyedRun(late("w1", Rejected)), i12, "key-over-its-limit")
	wantViolation(t, checkKeyedRun(late("w2", Unknown)), i12, "key-over-its-limit")
}

// A task without a limit of its own has a limit of one, and so has every task of
// the ordered queue whatever its create said.
func TestCheck_I12_OneAtATime(t *testing.T) {
	r := keyedRun()
	r.changeTasks(cmdKeyed, func(t *Task) { t.ConcurrencyLimit = 0 })
	if v := theViolation(t, checkKeyedRun(r), "key-over-its-limit"); v.Task != "k-2" || !strings.Contains(v.Detail, "limit is 1") {
		t.Fatalf("the violation is not about the second task: %+v", v)
	}

	r = keyedRun()
	r.changeTasks(cmdOrdered, func(t *Task) { t.ConcurrencyLimit = 5 })
	// The third task is handed out before the second one has ended.
	r.op(KindClaim, 15_100).End = at(15_250)
	wantViolation(t, checkKeyedRun(r), i12, "key-over-its-limit")
}

// outOfOrder is the run with keys, but the first task of the ordered key comes back
// and the next one is handed out before it, to a worker that is done with it by the
// time the first one is handed out again.
func outOfOrder() *run {
	r := keyedRun()
	first, next, done := r.op(KindClaim, 11_200), r.op(KindClaim, 14_900), r.op(KindResult, 15_300)
	first.Start, first.End = at(11_290), at(11_300)
	next.Start, next.End = at(11_220), at(11_230)
	done.Start, done.End = at(11_240), at(11_260)
	return r
}

func TestCheck_I12_DeliveredOutOfOrder(t *testing.T) {
	v := theViolation(t, checkKeyedRun(outOfOrder()), "delivered-out-of-order")
	if v.Task != "o-2" || !slices.Equal(v.Related, []string{"o-1"}) || !strings.Contains(v.Detail, "result") {
		t.Fatalf("the violation says too little: %+v", v)
	}
}

// Two creates that were on their way at the same time have no order, and neither
// have tasks of different keys. Without an ordered queue nothing is checked.
func TestCheck_I12_OrderIsThatOfTheAnswers(t *testing.T) {
	for name, change := range map[string]func(r *run){
		"creates side by side": func(r *run) { r.op(KindCreate, 11_021).Start = at(11_019) },
		"an earlier copy of the later create": func(r *run) {
			r.create(10_900, 11_005, Unknown, Op{Logical: "o-2", Command: cmdOrdered}, nil)
		},
		"another key": func(r *run) {
			r.changeTasks(cmdOrdered, func(t *Task) {
				if t.ID == "o-2" {
					t.ConcurrencyKey = "b"
				}
			})
		},
	} {
		r := outOfOrder()
		change(r)
		if rep := checkKeyedRun(r); !rep.OK() {
			t.Errorf("%s: %v", name, rep.Violations)
		}
	}
	if rep := checkRun(outOfOrder()); !rep.OK() {
		t.Errorf("a queue that is not ordered: %v", rep.Violations)
	}
}
