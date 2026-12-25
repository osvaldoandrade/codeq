package chaos

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// cancel records a cancel; answer is the task of an acknowledged one.
func (r *run) cancel(start, end int, outcome Outcome, taskID, reason string, answer *Task) *run {
	return r.add(Op{
		Kind: KindCancel, Client: "producer-1", Node: "n2", Start: at(start), End: at(end), Outcome: outcome,
		TaskID: taskID, Token: reason, Task: answer,
	})
}

// heartbeat records an acknowledged heartbeat, and whether the server told the
// worker of a cancel.
func (r *run) heartbeat(start, end int, worker, delivery, taskID string, cancelRequested bool) *run {
	r.followup(KindHeartbeat, start, end, Ack, worker, delivery, taskID)
	r.ops[len(r.ops)-1].CancelRequested = cancelRequested
	return r
}

// ended is t once it was cancelled at ms.
func ended(t Task, ms int) *Task {
	t.Status, t.UpdatedAt = StatusCancelled, at(ms)
	return &t
}

// requested is t once a cancel found it in the hands of its first worker at ms.
func requested(t Task, ms int, reason string) Task {
	t.Status, t.Attempts, t.UpdatedAt = StatusInProgress, 1, at(ms)
	t.CancelRequestedAt, t.CancelReason = at(ms).Format(time.RFC3339Nano), reason
	return t
}

// Tasks of the run with cancels.
var (
	taskOutdated  = func() Task { t := task("x-1", cmdDedup, "x1", 10_010); t.DedupKey = "kc"; return t }()
	taskNewer     = func() Task { t := task("x-2", cmdDedup, "x2", 10_210); t.DedupKey = "kc"; return t }()
	taskStopped   = task("x-3", cmdMain, "x3", 11_010)
	taskOutrun    = task("x-4", cmdMain, "x4", 12_010)
	taskGivenBack = task("x-5", cmdMain, "x5", 13_010)
	taskKept      = task("x-6", cmdMain, "x6", 14_010)

	heldStopped   = requested(taskStopped, 11_210, "r-3")
	heldOutrun    = requested(taskOutrun, 12_210, "r-4")
	heldGivenBack = requested(taskGivenBack, 13_210, "r-5")
)

// cancelledRun is the valid run with every way a cancel can go. It breaks no
// invariant either.
func cancelledRun() *run {
	r := validRun()

	// A waiting task is cancelled, which frees its deduplication key for the
	// one that takes its place. A second cancel changes nothing.
	r.create(10_000, 10_020, Ack, Op{Logical: "x1", DedupKey: "kc", Command: cmdDedup}, &taskOutdated)
	r.cancel(10_100, 10_120, Ack, "x-1", "r-1", ended(taskOutdated, 10_110))
	r.create(10_200, 10_220, Ack, Op{Logical: "x2", DedupKey: "kc", Command: cmdDedup}, &taskNewer)
	r.cancel(10_300, 10_320, Ack, "x-1", "r-1-again", ended(taskOutdated, 10_110))
	r.claim(10_400, 10_420, "w1", "d20", taskNewer, 1)
	r.result(10_500, 10_520, Ack, "w1", "d20", "x-2", StatusCompleted, "tok-x2")
	r.finish(taskOutdated, StatusCancelled, 0, "r-1")
	r.finish(taskNewer, StatusCompleted, 1, "tok-x2")

	// A worker hears of a cancel with its next heartbeat, and stops.
	r.create(11_000, 11_020, Ack, Op{Logical: "x3"}, &taskStopped)
	r.claim(11_100, 11_120, "w1", "d21", taskStopped, 1)
	r.heartbeat(11_150, 11_170, "w1", "d21", "x-3", false)
	r.cancel(11_200, 11_220, Ack, "x-3", "r-3", &heldStopped)
	r.heartbeat(11_300, 11_320, "w1", "d21", "x-3", true)
	r.result(11_400, 11_420, Ack, "w1", "d21", "x-3", StatusCancelled, "tok-x3")
	r.finish(heldStopped, StatusCancelled, 1, "tok-x3")

	// Another worker has done the work by then.
	r.create(12_000, 12_020, Ack, Op{Logical: "x4"}, &taskOutrun)
	r.claim(12_100, 12_120, "w2", "d22", taskOutrun, 1)
	r.cancel(12_200, 12_220, Ack, "x-4", "r-4", &heldOutrun)
	r.result(12_300, 12_320, Ack, "w2", "d22", "x-4", StatusCompleted, "tok-x4")
	r.finish(heldOutrun, StatusCompleted, 1, "tok-x4")

	// A third gives the task back, and that ends it. The client does not get
	// the answer to its cancel and sends it again.
	r.create(13_000, 13_020, Ack, Op{Logical: "x5"}, &taskGivenBack)
	r.claim(13_100, 13_120, "w1", "d23", taskGivenBack, 1)
	r.cancel(13_200, 17_200, Unknown, "x-5", "r-5", nil)
	r.followup(KindNack, 13_300, 13_320, Ack, "w1", "d23", "x-5")
	r.cancel(17_300, 17_320, Ack, "x-5", "r-5", ended(heldGivenBack, 13_310))
	r.finish(heldGivenBack, StatusCancelled, 1, "r-5")

	// A worker says CANCELLED although nobody asked. It is refused and does the
	// work, and then the cancel comes too late.
	r.create(14_000, 14_020, Ack, Op{Logical: "x6"}, &taskKept)
	r.claim(14_100, 14_120, "w2", "d24", taskKept, 1)
	r.result(14_200, 14_220, Rejected, "w2", "d24", "x-6", StatusCancelled, "tok-x6-dropped")
	r.result(14_300, 14_320, Ack, "w2", "d24", "x-6", StatusCompleted, "tok-x6")
	r.cancel(14_400, 14_420, Rejected, "x-6", "r-6", nil)
	r.finish(taskKept, StatusCompleted, 1, "tok-x6")
	return r
}

// op returns the operation of the given kind that started at ms, which has to
// be there.
func (r *run) op(kind Kind, ms int) *Op {
	for i := range r.ops {
		if r.ops[i].Kind == kind && r.ops[i].Start.Equal(at(ms)) {
			return &r.ops[i]
		}
	}
	panic(fmt.Sprintf("the run has no %s at %d ms", kind, ms))
}

func TestCheck_CancelsThatHoldBreakNothing(t *testing.T) {
	r := cancelledRun()
	if rep := checkRun(r); !rep.OK() || len(rep.Notes) != 0 {
		t.Fatalf("a valid run was rejected: %v %v", rep.Violations, rep.Notes)
	}
	// The history on disk says as much as the one in memory.
	var onDisk bytes.Buffer
	if err := WriteJSONL(&onDisk, r.ops); err != nil {
		t.Fatalf("WriteJSONL: %v", err)
	}
	back := run{final: r.final}
	for dec := json.NewDecoder(&onDisk); dec.More(); {
		var op Op
		if err := dec.Decode(&op); err != nil {
			t.Fatalf("read the history back: %v", err)
		}
		back.ops = append(back.ops, op)
	}
	if rep := checkRun(&back); !rep.OK() || len(back.ops) != len(r.ops) {
		t.Fatalf("the history read back, %d of %d operations, is judged differently: %v", len(back.ops), len(r.ops), rep.Violations)
	}
}

// Each case is a server that breaks a cancel in one way.
func TestCheck_I11_ABrokenCancel(t *testing.T) {
	cases := []struct {
		name, rule string
		// also lists the invariants that such a server breaks as well.
		also []string
		harm func(r *run)
	}{
		{
			name: "the answer shows no request", rule: "cancel-changed-nothing",
			harm: func(r *run) {
				held := taskOutrun
				held.Status = StatusInProgress
				r.op(KindCancel, 12_200).Task = &held
			},
		},
		{
			name: "the answer shows another task", rule: "cancel-changed-nothing",
			harm: func(r *run) { r.op(KindCancel, 11_200).Task = &heldOutrun },
		},
		{
			name: "a cancelled task is delivered", rule: "delivered-after-cancel",
			harm: func(r *run) { r.claim(17_400, 17_420, "w2", "d-late", heldGivenBack, 2) },
		},
		{
			name: "a task is delivered again after a request", rule: "delivered-after-cancel",
			harm: func(r *run) {
				first := r.op(KindCancel, 13_200)
				first.Outcome, first.End, first.Task = Ack, at(13_220), &heldGivenBack
				r.claim(13_400, 13_420, "w2", "d-late", heldGivenBack, 2)
			},
		},
		{
			// The claim and the cancel run at the same time, and both are told
			// that they have the task.
			name: "a claim in flight gets a cancelled task", rule: "cancelled-under-valid-lease",
			harm: func(r *run) { r.claim(10_050, 10_130, "w2", "d-race", taskOutdated, 1) },
		},
		{
			name: "a cancelled task waits again", rule: "cancel-undone", also: []string{i1},
			harm: func(r *run) { r.finish(taskOutdated, StatusPending, 0, "") },
		},
		{
			name: "a cancelled task is gone", rule: "cancel-undone", also: []string{i1},
			harm: func(r *run) { r.eachNode(func(n *NodeState) { delete(n.Tasks, "x-1") }) },
		},
		{
			// A heartbeat, say, wrote the task as it was before the request.
			name: "the request is overwritten", rule: "cancel-request-lost",
			harm: func(r *run) { r.finish(taskOutrun, StatusCompleted, 1, "tok-x4") },
		},
		{
			name: "a later request replaces the first", rule: "cancel-request-lost",
			harm: func(r *run) {
				replaced := heldOutrun
				replaced.CancelReason = "r-4-again"
				r.finish(replaced, StatusCompleted, 1, "tok-x4")
			},
		},
		{
			name: "a withdrawn task is dead-lettered", rule: "cancel-request-ignored",
			harm: func(r *run) {
				dead := heldGivenBack
				dead.MaxAttempts = 1
				r.finish(dead, StatusFailed, 1, "")
			},
		},
		{
			name: "a task that nobody cancelled ends CANCELLED", rule: "cancelled-without-cancel",
			harm: func(r *run) {
				for _, ms := range []int{13_200, 17_300} {
					refused := r.op(KindCancel, ms)
					refused.Outcome, refused.Task = NotWritten, nil
				}
			},
		},
		{
			name: "no result says that the task was cancelled", rule: "cancelled-without-result",
			harm: func(r *run) { r.eachNode(func(n *NodeState) { delete(n.Results, "x-1") }) },
		},
		{
			name: "the result gives a reason of its own", rule: "cancelled-for-another-reason",
			harm: func(r *run) { r.finish(taskOutdated, StatusCancelled, 0, "r-unheard-of") },
		},
		{
			name: "a worker drops a task that nobody cancelled", rule: "cancelled-result-unasked", also: []string{i1},
			harm: func(r *run) { r.op(KindResult, 14_200).Outcome = Ack },
		},
		{
			name: "the worker does not hear of the cancel", rule: "request-not-shown",
			harm: func(r *run) { r.op(KindHeartbeat, 11_300).CancelRequested = false },
		},
		{
			name: "the worker hears of a cancel that nobody has sent yet", rule: "request-nobody-made",
			harm: func(r *run) { r.op(KindHeartbeat, 11_150).CancelRequested = true },
		},
		{
			name: "a cancel does not find its task", rule: "cancel-missed-its-task",
			harm: func(r *run) {
				missed := r.op(KindCancel, 14_400)
				missed.Status, missed.Error = 404, codeTaskNotFound
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := cancelledRun()
			tc.harm(r)
			wantViolation(t, checkRun(r), i11, tc.rule, tc.also...)
		})
	}
}

// What a client cannot tell from a broken cancel is no violation.
func TestCheck_I11_WhatProvesNothing(t *testing.T) {
	cases := map[string]func(r *run){
		"a node that does not have the route yet": func(r *run) {
			unknown := r.op(KindCancel, 14_400)
			unknown.Status, unknown.Error = 404, "not_found"
		},
		"a cancel sent before the create was acknowledged": func(r *run) {
			early := r.op(KindCancel, 14_400)
			early.Start, early.Status, early.Error = at(14_010), 404, codeTaskNotFound
		},
		"a heartbeat that crosses the cancel": func(r *run) {
			crossing := r.op(KindHeartbeat, 11_300)
			crossing.Start, crossing.CancelRequested = at(11_210), false
		},
		"a lease that may have run out": func(r *run) {
			r.claim(10_050, 10_070, "w2", "d-silent", taskOutdated, 1)
			r.cancel(13_100, 13_120, Ack, "x-1", "r-1-late", ended(taskOutdated, 10_110))
			// The cancels that were answered while the lease stood are not there.
			kept := r.ops[:0]
			for _, op := range r.ops {
				if op.Kind != KindCancel || op.TaskID != "x-1" || op.Token == "r-1-late" {
					kept = append(kept, op)
				}
			}
			r.ops = kept
			r.finish(taskOutdated, StatusCancelled, 1, "r-1-late")
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := cancelledRun()
			change(r)
			if rep := checkRun(r); !rep.OK() {
				t.Fatalf("reported: %v", rep.Violations)
			}
		})
	}
}

// The server acknowledged a COMPLETED result, and a cancel took it back.
func TestCheck_I1_AcknowledgedResultReplaced(t *testing.T) {
	r := cancelledRun()
	r.finish(heldOutrun, StatusCancelled, 1, "r-4")
	rep := checkRun(r)
	wantViolation(t, rep, i1, "acknowledged-result-replaced")
	if len(rep.Violations) != 1 || !strings.Contains(rep.Violations[0].Detail, "ended CANCELLED") {
		t.Fatalf("want one violation that names the end, got %v", rep.Violations)
	}
}

func TestCheck_I2_HeartbeatOfANonHolder(t *testing.T) {
	r := validRun()
	// The second worker holds the task from 6020 ms.
	r.heartbeat(6050, 6070, "w1", "d5", "u-d", false)
	wantViolation(t, checkRun(r), i2, "accepted-from-non-holder")
}

// A heartbeat keeps the task. It does not explain why somebody else gets it.
func TestCheck_I2_AHeartbeatGivesNothingBack(t *testing.T) {
	r := validRun()
	r.heartbeat(1400, 1420, "w1", "d5", "u-d", false)
	r.claim(1500, 1520, "w2", "d-early", taskLapsed, 2)
	wantViolation(t, checkRun(r), i2, "delivered-under-valid-lease")
}

func TestCheck_I4_JoinedCancelledTask(t *testing.T) {
	r := cancelledRun()
	// The key still names the task that was cancelled by 10,120 ms.
	r.create(10_150, 10_170, Ack, Op{Logical: "late", DedupKey: "kc", Command: cmdDedup}, &taskOutdated)
	wantViolation(t, checkRun(r), i4, "joined-cancelled-task")
}

// The server gave the key away before it cancelled the task that held it.
func TestCheck_I4_CreatedBeforeTheCancelOfAnother(t *testing.T) {
	early := func(r *run) {
		extra := task("x-7", cmdDedup, "x7", 10_050)
		extra.DedupKey = "kc"
		r.create(10_040, 10_060, Ack, Op{Logical: "x7", DedupKey: "kc", Command: cmdDedup}, &extra)
		r.claim(10_070, 10_090, "w1", "d-x7", extra, 1)
		r.result(10_095, 10_099, Ack, "w1", "d-x7", "x-7", StatusCompleted, "tok-x7")
		r.finish(extra, StatusCompleted, 1, "tok-x7")
	}
	r := cancelledRun()
	early(r)
	wantViolation(t, checkRun(r), i4, "created-while-another-waited")

	// A claim whose answer got lost may have released the key before: the
	// server took the delivery back, and the task counts it as a deferral.
	unseen := cancelledRun()
	early(unseen)
	deferred := taskOutdated
	deferred.Deferrals = 1
	for _, ms := range []int{10_100, 10_300} {
		unseen.op(KindCancel, ms).Task = ended(deferred, 10_110)
	}
	unseen.finish(deferred, StatusCancelled, 0, "r-1")
	if rep := checkRun(unseen); !rep.OK() {
		t.Fatalf("an inconclusive pair was rejected: %v", rep.Violations)
	}
}
