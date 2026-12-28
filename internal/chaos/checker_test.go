package chaos

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCheck_ValidRunBreaksNothing(t *testing.T) {
	rep := checkRun(validRun())
	if !rep.OK() {
		t.Fatalf("a valid run was rejected: %v", rep.Violations)
	}
	if len(rep.Notes) != 0 {
		t.Fatalf("a valid run produced notes: %v", rep.Notes)
	}
}

func TestCheck_EmptyRun(t *testing.T) {
	if rep := Check(nil, FinalState{}, DefaultOptions()); !rep.OK() {
		t.Fatalf("an empty run was rejected: %v", rep.Violations)
	}
}

// A server that acknowledges a create it then loses (for example one that
// answers before the write is committed) leaves the client with a task no
// node can read. This is the evidence the harness exists to produce.
func TestCheck_I1_AcknowledgedTaskLost(t *testing.T) {
	r := validRun()
	r.eachNode(func(n *NodeState) {
		delete(n.Tasks, "t-a")
		delete(n.Results, "t-a")
	})
	wantViolation(t, checkRun(r), i1, "acked-task-missing")
}

func TestCheck_I1_AcknowledgedTaskLostOnOneNode(t *testing.T) {
	r := validRun()
	delete(r.final.Nodes[2].Tasks, "u-b")
	delete(r.final.Nodes[2].Results, "u-b")
	rep := checkRun(r)
	wantViolation(t, rep, i1, "acked-task-missing", i7)
	if !strings.Contains(rep.Violations[0].Detail, "n3") {
		t.Fatalf("the violation does not name the node: %s", rep.Violations[0])
	}
}

func TestCheck_I1_TaskNotFinished(t *testing.T) {
	r := validRun()
	// The create was acknowledged and no worker ever received the task.
	stuck := task("u-z", cmdMain, "z", 5000)
	r.create(4990, 5010, Ack, Op{Logical: "z"}, &stuck)
	r.finish(stuck, StatusPending, 0, "")
	rep := checkRun(r)
	wantViolation(t, rep, i1, "task-not-finished")
	if !strings.Contains(rep.Violations[0].Detail, "create acknowledged: true") {
		t.Fatalf("the violation hides that the create was acknowledged: %s", rep.Violations[0])
	}
}

// The server acknowledged the result and the task is back to waiting: a
// lease-expiry requeue computed from the task as it was before the result
// overwrote the completion.
func TestCheck_I1_AcknowledgedResultUndone(t *testing.T) {
	r := validRun()
	r.eachNode(func(n *NodeState) {
		reopened := n.Tasks["u-d"]
		reopened.Status, reopened.Location = StatusPending, "DELAYED_ZSET"
		n.Tasks["u-d"] = reopened
	})
	rep := checkRun(r)
	wantViolation(t, rep, i1, "acknowledged-result-undone")
	if len(rep.Violations) != 1 {
		t.Fatalf("want the one violation, got %v", rep.Violations)
	}
}

// A task whose create was never acknowledged is not promised to exist, but
// when it exists it has to finish like any other.
func TestCheck_I1_UnacknowledgedTaskNotFinished(t *testing.T) {
	r := validRun()
	orphan := task("u-x", cmdMain, "x", 5000)
	r.create(4990, 7990, Unknown, Op{Logical: "x"}, nil)
	r.finish(orphan, StatusInProgress, 1, "")
	rep := checkRun(r)
	wantViolation(t, rep, i1, "task-not-finished")
	if !strings.Contains(rep.Violations[0].Detail, "create acknowledged: false") {
		t.Fatalf("the violation hides that the create was not acknowledged: %s", rep.Violations[0])
	}
}

func TestCheck_I1_CompletedWithoutResult(t *testing.T) {
	r := validRun()
	r.eachNode(func(n *NodeState) { delete(n.Results, "u-b") })
	wantViolation(t, checkRun(r), i1, "completed-without-result")
}

// A result the server refused cannot be what finished the task, whether it
// judged the result or said that it could not write it.
func TestCheck_I1_CompletedWithoutSubmission(t *testing.T) {
	for _, refusal := range []Outcome{Rejected, NotWritten} {
		r := validRun()
		for i := range r.ops {
			if r.ops[i].Kind == KindResult && r.ops[i].TaskID == "u-b" {
				r.ops[i].Outcome = refusal
			}
		}
		wantViolation(t, checkRun(r), i1, "completed-without-submission")
	}
}

func TestCheck_I1_StoredResultWasRejected(t *testing.T) {
	r := validRun()
	// The server refused the late result of the first worker, yet stores it.
	r.eachNode(func(n *NodeState) { n.Results["u-d"] = Result{Status: StatusCompleted, Token: "tok-d-late"} })
	wantViolation(t, checkRun(r), i1, "stored-result-not-submitted")
}

func TestCheck_I1_FailedWithoutCause(t *testing.T) {
	r := validRun()
	r.eachNode(func(n *NodeState) {
		dead := n.Tasks["u-c"]
		dead.Status, dead.Attempts, dead.MaxAttempts = StatusFailed, 3, 100
		n.Tasks["u-c"] = dead
		delete(n.Results, "u-c")
	})
	wantViolation(t, checkRun(r), i1, "failed-without-cause")
}

func TestCheck_I1_DeliveredAfterFinish(t *testing.T) {
	r := validRun()
	// The task was completed under a valid lease at 620 ms; ten seconds
	// later, long after that lease would have ended, it is handed out again.
	r.claim(10_600, 10_620, "w1", "d-again", taskIdem, 2)
	wantViolation(t, checkRun(r), i1, "delivered-after-finish")
}

func TestCheck_I1_FinishedTwice(t *testing.T) {
	r := validRun()
	// The first worker gave the task back, the second finished it under its
	// lease. A stale copy of the first worker's result must not be
	// acknowledged after that.
	r.result(1300, 1320, Ack, "w1", "d3", "u-c", StatusCompleted, "tok-c-stale")
	wantViolation(t, checkRun(r), i1, "finished-twice")
}

func TestCheck_I2_TwoDeliveriesFinished(t *testing.T) {
	r := validRun()
	// A second worker receives the task 50 ms after the first, and the
	// server acknowledges the result of each.
	r.claim(1350, 1370, "w2", "d-early", taskLapsed, 2)
	r.result(1380, 1395, Ack, "w2", "d-early", "u-d", StatusCompleted, "tok-d-early")
	r.result(1400, 1420, Ack, "w1", "d5", "u-d", StatusCompleted, "tok-d-first")
	rep := checkRun(r)
	wantViolation(t, rep, i2, "two-deliveries-finished", i1)
	wantViolation(t, rep, i2, "delivered-under-valid-lease", i1)
}

// The server may refuse a result that comes after the lease ran out. One that
// it acknowledged is final like any other: nobody gets the task again, and no
// second result is acknowledged.
func TestCheck_I1_LateResultOnceAcknowledgedIsFinal(t *testing.T) {
	r := validRun()
	for i := range r.ops {
		if r.ops[i].Token == "tok-d-late" {
			r.ops[i].Outcome, r.ops[i].Start, r.ops[i].End = Ack, at(4400), at(4420)
		}
	}
	rep := checkRun(r)
	wantViolation(t, rep, i1, "delivered-after-finish")
	wantViolation(t, rep, i1, "finished-twice")
}

func TestCheck_I2_DeliveredUnderValidLease(t *testing.T) {
	r := validRun()
	// A second worker receives the task 200 ms after the first, which has
	// neither answered nor run out of lease.
	r.claim(1500, 1520, "w2", "d-early", taskLapsed, 2)
	wantViolation(t, checkRun(r), i2, "delivered-under-valid-lease")
}

func TestCheck_I2_RedeliveryAfterAbandonIsAllowed(t *testing.T) {
	r := validRun()
	r.followup(KindAbandon, 1400, 1420, Unknown, "w1", "d5", "u-d")
	r.claim(1500, 1520, "w2", "d-early", taskLapsed, 2)
	if rep := checkRun(r); !rep.OK() {
		t.Fatalf("a redelivery after an abandon of unknown outcome was rejected: %v", rep.Violations)
	}
}

// The server said that it did not write the abandon, so the lease stands.
func TestCheck_I2_RedeliveryAfterAnAbandonNotWritten(t *testing.T) {
	r := validRun()
	r.followup(KindAbandon, 1400, 1420, NotWritten, "w1", "d5", "u-d")
	r.claim(1500, 1520, "w2", "d-early", taskLapsed, 2)
	wantViolation(t, checkRun(r), i2, "delivered-under-valid-lease")
}

func TestCheck_I2_AcceptedFromNonHolder(t *testing.T) {
	r := validRun()
	// The first worker lost its lease; the second one holds the task from
	// 6020 ms. The server must refuse the first worker's nack.
	r.followup(KindNack, 6050, 6070, Ack, "w1", "d5", "u-d")
	wantViolation(t, checkRun(r), i2, "accepted-from-non-holder")
}

func TestCheck_I3_CreateMadeTwoTasks(t *testing.T) {
	r := validRun()
	// The retry of the named create made a second task.
	twin := task("u-a2", cmdMain, "a", 3260)
	r.claim(3500, 3520, "w2", "d-twin", twin, 1)
	r.result(3600, 3620, Ack, "w2", "d-twin", "u-a2", StatusCompleted, "tok-a2")
	r.finish(twin, StatusCompleted, 1, "tok-a2")
	wantViolation(t, checkRun(r), i3, "create-made-two-tasks")
}

func TestCheck_I3_IdempotencyKeyAnsweredWithTwoTasks(t *testing.T) {
	r := validRun()
	other := task("u-b2", cmdMain, "b", 460)
	for i := range r.ops {
		if r.ops[i].Kind == KindCreate && r.ops[i].IdemKey == "i-b" && r.ops[i].Start.Equal(at(450)) {
			r.ops[i].Task = &other
		}
	}
	r.claim(4000, 4020, "w2", "d-b2", other, 1)
	r.result(4100, 4120, Ack, "w2", "d-b2", "u-b2", StatusCompleted, "tok-b2")
	r.finish(other, StatusCompleted, 1, "tok-b2")
	wantViolation(t, checkRun(r), i3, "idempotency-key-two-tasks")
}

func TestCheck_I3_CreateAnsweredWithOtherTask(t *testing.T) {
	r := validRun()
	for i := range r.ops {
		if r.ops[i].Kind == KindCreate && r.ops[i].TaskID == "t-a" && r.ops[i].Outcome == Ack {
			r.ops[i].Task = &taskIdem
		}
	}
	rep := checkRun(r)
	wantViolation(t, rep, i3, "create-answered-other-id")
	wantViolation(t, rep, i3, "create-answered-other-task")
}

func TestCheck_I3_TaskCreatedTwice(t *testing.T) {
	r := validRun()
	// After a leader change the retried create wrote the task again.
	r.eachNode(func(n *NodeState) {
		again := n.Tasks["t-a"]
		again.CreatedAt = at(3260)
		n.Tasks["t-a"] = again
	})
	wantViolation(t, checkRun(r), i3, "task-created-twice")
}

func TestCheck_I4_CreatedWhileAnotherWaited(t *testing.T) {
	r := validRun()
	// A third task of the key is created at 2060 ms, before the first one
	// is claimed at 2110 ms.
	extra := task("u-k2", cmdDedup, "j", 2060)
	extra.DedupKey = "k"
	r.create(2055, 2075, Ack, Op{Logical: "j", DedupKey: "k", Command: cmdDedup}, &extra)
	r.claim(2600, 2620, "w1", "d-k2", extra, 1)
	r.result(2700, 2720, Ack, "w1", "d-k2", "u-k2", StatusCompleted, "tok-k2")
	r.finish(extra, StatusCompleted, 1, "tok-k2")
	wantViolation(t, checkRun(r), i4, "created-while-another-waited")
}

// Without a worker having seen the first claim, the checker cannot place the
// release of the key and stays silent.
func TestCheck_I4_FirstClaimUnseenIsInconclusive(t *testing.T) {
	r := validRun()
	// The only claim of the first task a worker saw reports three attempts,
	// so an earlier claim, which released the key, went unseen.
	for i := range r.ops {
		if r.ops[i].Delivery == "d10" && r.ops[i].Kind == KindClaim {
			r.ops[i].Task.Attempts = 3
		}
	}
	extra := task("u-k2", cmdDedup, "j", 2060)
	extra.DedupKey = "k"
	r.claim(2150, 2170, "w2", "d-k2", extra, 1)
	r.result(2180, 2195, Ack, "w2", "d-k2", "u-k2", StatusCompleted, "tok-k2")
	r.finish(extra, StatusCompleted, 1, "tok-k2")
	if rep := checkRun(r); !rep.OK() {
		t.Fatalf("an inconclusive pair was rejected: %v", rep.Violations)
	}
}

// A delivery that is given back unused is no attempt, so the claim after it
// reports one attempt too. When that claim waited for a task it may even have been
// sent first. It says nothing about when the key was released, whether a worker saw
// the claim before it or the server took that one back undelivered.
func TestCheck_I4_ClaimAfterADeferralIsNotTheFirst(t *testing.T) {
	for _, seen := range []bool{true, false} {
		r := validRun()
		first, second := task("u-y1", cmdDedup, "y1", 2701), task("u-y2", cmdDedup, "y2", 2751)
		first.DedupKey, second.DedupKey = "y", "y"
		r.create(2700, 2720, Ack, Op{Logical: "y1", DedupKey: "y", Command: cmdDedup}, &first)
		if seen {
			r.claim(2733, 2749, "w1", "d-y1", first, 1)
			r.followup(KindAbandon, 2754, 2776, Ack, "w1", "d-y1", "u-y1")
		}
		r.create(2750, 2776, Ack, Op{Logical: "y2", DedupKey: "y", Command: cmdDedup}, &second)
		first.Deferrals = 1
		r.claim(2730, 2808, "w2", "d-y2", first, 1)
		r.result(2850, 2870, Ack, "w2", "d-y2", "u-y1", StatusCompleted, "tok-y1")
		r.finish(first, StatusCompleted, 1, "tok-y1")
		r.worked(2900, second)
		if rep := checkRun(r); !rep.OK() {
			t.Errorf("first claim seen: %v; a valid run was rejected: %v", seen, rep.Violations)
		}
	}
}

func TestCheck_I4_JoinedClaimedTask(t *testing.T) {
	r := validRun()
	// The key was released by the claim at 2120 ms; a create sent after
	// that must not be answered with the claimed task.
	r.create(2250, 2270, Ack, Op{Logical: "late", DedupKey: "k", Command: cmdDedup}, &taskDedup1)
	wantViolation(t, checkRun(r), i4, "joined-claimed-task")
}

func TestCheck_I4_JoinedAnotherKey(t *testing.T) {
	r := validRun()
	r.create(2040, 2060, Ack, Op{Logical: "other", DedupKey: "another-key", Command: cmdDedup}, &taskDedup1)
	wantViolation(t, checkRun(r), i4, "joined-another-key")
}

func TestCheck_I5_TwoTasksInOneSlot(t *testing.T) {
	r := validRun()
	// A new leader fired the slot of second 2 again, 500 ms after the first.
	twin := task("s-2b", cmdTick, "", 2540)
	r.claim(2650, 2670, "w1", "d-s2b", twin, 1)
	r.result(2680, 2695, Ack, "w1", "d-s2b", "s-2b", StatusCompleted, "tok-s2b")
	r.finish(twin, StatusCompleted, 1, "tok-s2b")
	wantViolation(t, checkRun(r), i5, "two-tasks-in-one-slot")
}

func TestCheck_I5_SlotRecordedWithTwoTasks(t *testing.T) {
	r := validRun()
	other := task("s-2c", cmdTick, "", 3100)
	r.claim(3200, 3220, "w1", "d-s2c", other, 1)
	r.result(3230, 3245, Ack, "w1", "d-s2c", "s-2c", StatusCompleted, "tok-s2c")
	r.finish(other, StatusCompleted, 1, "tok-s2c")
	r.fired(3300, 2, "s-2c")
	wantViolation(t, checkRun(r), i5, "slot-has-two-tasks")
}

func TestCheck_I5_TaskRecordedForTwoSlots(t *testing.T) {
	r := validRun()
	r.fired(3300, 3, "s-2")
	wantViolation(t, checkRun(r), i5, "task-has-two-slots")
}

func TestCheck_I5_TaskCreatedBeforeItsSlot(t *testing.T) {
	r := validRun()
	early := task("s-5", cmdTick, "", 4500)
	r.claim(4600, 4620, "w1", "d-s5", early, 1)
	r.result(4630, 4645, Ack, "w1", "d-s5", "s-5", StatusCompleted, "tok-s5")
	r.finish(early, StatusCompleted, 1, "tok-s5")
	r.fired(5200, 5, "s-5")
	wantViolation(t, checkRun(r), i5, "task-before-its-slot")
}

// A new leader fired the slot of second 2 again, late enough for the copy
// to fall into the next second. The times alone look like a healthy
// schedule; the schedule's own records give the copy away, because the
// slots it could belong to are recorded with other tasks.
func TestCheck_I5_TaskWithoutSlot(t *testing.T) {
	r := validRun()
	copyOfSlot2 := task("s-2x", cmdTick, "", 3100)
	slot4 := task("s-4", cmdTick, "", 4050)
	for _, extra := range []Task{copyOfSlot2, slot4} {
		r.claim(4500, 4520, "w1", "d-"+extra.ID, extra, 1)
		r.result(4530, 4545, Ack, "w1", "d-"+extra.ID, extra.ID, StatusCompleted, "tok-"+extra.ID)
		r.finish(extra, StatusCompleted, 1, "tok-"+extra.ID)
	}
	// Slot 3 was skipped by design; slot 4 has its task. Had the copy been
	// the task of slot 3, the record of slot 3 would name it.
	r.fired(4700, 4, "s-4")
	if rep := checkRun(r); !rep.OK() {
		t.Fatalf("a task whose slot was never read was rejected: %v", rep.Violations)
	}
	r.fired(3500, 3, "s-3-other")
	wantViolation(t, checkRun(r), i5, "task-without-slot")
}

func TestCheck_I5_ScheduleDidNotResume(t *testing.T) {
	r := validRun()
	kept := r.ops[:0]
	for _, op := range r.ops {
		if (op.Task != nil && op.Task.ID == "s-3") || op.TaskID == "s-3" || (op.Schedule != nil && op.Schedule.LastTaskID == "s-3") {
			continue
		}
		kept = append(kept, op)
	}
	r.ops = kept
	r.eachNode(func(n *NodeState) {
		delete(n.Tasks, "s-3")
		delete(n.Results, "s-3")
	})
	wantViolation(t, checkRun(r), i5, "schedule-did-not-resume")
}

// The schedule that fires every slot has six tasks in one second and that is
// correct, so the rules of the other schedule cannot judge it. Between two
// slots that it recorded there have to be as many tasks as slots, whether the
// reads saw its history or only the slot it fired last.
func TestCheck_I5_OneTaskForEverySlot(t *testing.T) {
	// history changes the entries of every read.
	history := func(r *run, change func(runs []SlotRun) []SlotRun) *run {
		for i := range r.ops {
			if view := r.ops[i].Schedule; view != nil {
				view.RecentRuns = change(view.RecentRuns)
			}
		}
		return r
	}
	for name, seen := range map[string]func(runs []SlotRun) []SlotRun{
		"with the history":    func(runs []SlotRun) []SlotRun { return runs },
		"without the history": func([]SlotRun) []SlotRun { return nil },
	} {
		if rep := checkRun(history(validRun(), seen)); !rep.OK() {
			t.Errorf("%s: six slots that fired in one second were rejected: %v", name, rep.Violations)
		}

		// A new leader fired the slot of second 5 again while it caught up.
		twice := validRun().worked(9700, task("c-5b", cmdCatchUp, "", 8085))
		rep := checkRun(history(twice, seen))
		wantViolation(t, rep, i5, "more-tasks-than-slots")
		if len(rep.Violations) != 1 || !strings.Contains(strings.Join(rep.Violations[0].Tasks(), " "), "c-5b") {
			t.Errorf("%s: want one violation that names the second task, got %+v", name, rep.Violations)
		}

		// It gave the slot of second 5 up.
		missed := history(validRun().lose("c-5"), func(runs []SlotRun) []SlotRun {
			for i := range runs {
				if runs[i].TaskID == "c-5" {
					runs[i] = SlotRun{Slot: runs[i].Slot, Outcome: "missed"}
				}
			}
			return runs
		})
		rep = checkRun(history(missed, seen))
		wantViolation(t, rep, i5, "slot-without-task")
		if len(rep.Violations) != 1 {
			t.Errorf("%s: want one violation for the slot, got %+v", name, rep.Violations)
		}
	}
}

// A schedule names the task it created, and then nobody has it. That says more
// than the number of tasks can: it holds for the last slot as well, and for a
// schedule that may skip slots.
func TestCheck_I5_RecordedTaskMissing(t *testing.T) {
	for _, id := range []string{"c-9", "c-5", "s-2"} {
		rep := checkRun(validRun().lose(id))
		wantViolation(t, rep, i5, "recorded-task-missing")
		if v := rep.Violations[0]; v.Task != id || v.Rule != "recorded-task-missing" {
			t.Errorf("want the violation to name %s, got %v", id, rep.Violations)
		}
	}
}

// Which tasks a violation names decides whether a person can find them.
func TestCheck_I5_ViolationNamesTheTasksBetweenTwoRecords(t *testing.T) {
	r := validRun().worked(9700, task("c-5b", cmdCatchUp, "", 8085))
	v := checkRun(r).Violations[0]
	if want := []string{"c-6", "c-5b"}; !reflect.DeepEqual(v.Tasks(), want) {
		t.Errorf("tasks %v, want %v: the task of the slot and the one before it that has none", v.Tasks(), want)
	}
	if want := "created for slot 12:00:06.000: 2 tasks were created for the 1 slots after 12:00:05.000 up to that one"; v.Detail != want {
		t.Errorf("detail %q, want %q", v.Detail, want)
	}
}

// The history is a record like the slot fired last: an entry that disagrees
// with what an earlier read said is a violation, wherever it stands.
func TestCheck_I5_HistoryContradictsItself(t *testing.T) {
	renamed := catchUpTasks()
	renamed[4].ID = "c-5x"
	wantViolation(t, checkRun(validRun().caughtUp(9460, renamed...)), i5, "slot-has-two-tasks")

	repeated := catchUpTasks()
	repeated[4] = repeated[3]
	wantViolation(t, checkRun(validRun().caughtUp(9460, repeated...)), i5, "task-has-two-slots")

	early := validRun()
	for i := range early.ops {
		if view := early.ops[i].Schedule; view != nil && len(view.RecentRuns) == 9 {
			view.RecentRuns[0].Slot, view.LastRunAt = at(9500), at(9500)
		}
	}
	wantViolation(t, checkRun(early), i5, "task-before-its-slot")
}

// Each schedule has to go on by itself after the heal.
func TestCheck_I5_CatchUpDidNotResume(t *testing.T) {
	r := validRun()
	for _, slot := range catchUpTasks()[2:] {
		r.lose(slot.ID)
	}
	r.ops = slices.DeleteFunc(r.ops, func(op Op) bool { return op.Schedule != nil && len(op.Schedule.RecentRuns) > 2 })
	rep := checkRun(r)
	wantViolation(t, rep, i5, "schedule-did-not-resume")
	if len(rep.Violations) != 1 || !strings.Contains(rep.Violations[0].Detail, cmdCatchUp) {
		t.Fatalf("want one violation that names the command, got %v", rep.Violations)
	}
}

func TestCheck_I5_SkippedWithoutSchedule(t *testing.T) {
	r := validRun()
	twin := task("s-2b", cmdTick, "", 2540)
	r.finish(twin, StatusCompleted, 1, "")
	if rep := Check(r.ops, r.final, DefaultOptions()); len(rep.Violations) != 1 || rep.Violations[0].Invariant != i1 {
		t.Fatalf("want only the missing result of the extra task, got %v", rep.Violations)
	}
}

func TestCheck_I6_NoWriteAfterFault(t *testing.T) {
	r := validRun()
	// Leave no create acknowledged in the fifteen seconds after the final heal.
	for i := range r.ops {
		if r.ops[i].Kind == KindCreate && r.ops[i].Logical == "p" {
			r.ops[i].Start, r.ops[i].End = at(8100), at(23_500)
		}
	}
	rep := checkRun(r)
	wantViolation(t, rep, i6, "no-write-after-fault")
	if len(rep.Violations) != 1 || !strings.Contains(rep.Violations[0].Detail, FaultFinalHeal) {
		t.Fatalf("want one violation naming the fault, got %v", rep.Violations)
	}
}

// A create sent before the fault ended says nothing about recovery.
func TestCheck_I6_WriteSentBeforeTheFaultDoesNotCount(t *testing.T) {
	r := validRun()
	for i := range r.ops {
		if r.ops[i].Kind == KindCreate && r.ops[i].Logical == "p" {
			r.ops[i].Start = at(8005)
		}
	}
	wantViolation(t, checkRun(r), i6, "no-write-after-fault")
}

func TestCheck_I7_NodesDisagreeOnTask(t *testing.T) {
	r := validRun()
	lagging := r.final.Nodes[1].Tasks["u-c"]
	lagging.Attempts = 1
	r.final.Nodes[1].Tasks["u-c"] = lagging
	wantViolation(t, checkRun(r), i7, "nodes-disagree-on-task")
}

func TestCheck_I7_NodesDisagreeOnResult(t *testing.T) {
	r := validRun()
	r.final.Nodes[2].Results["u-c"] = Result{Status: StatusCompleted, Token: "tok-other"}
	wantViolation(t, checkRun(r), i7, "nodes-disagree-on-result")
}

func TestCheck_I7_NodesDisagreeOnQueue(t *testing.T) {
	r := validRun()
	r.final.Nodes[0].Queues[cmdMain] = QueueStats{DLQ: 2}
	wantViolation(t, checkRun(r), i7, "nodes-disagree-on-queue")

	r = validRun()
	r.final.Nodes[2].Queues[cmdMain] = QueueStats{DLQ: 1, Paused: true}
	rep := checkRun(r)
	wantViolation(t, rep, i7, "nodes-disagree-on-queue")
	if !strings.Contains(rep.Violations[0].Detail, "n3: ready 0, delayed 0, in progress 0, dlq 1, paused true") {
		t.Fatalf("the violation does not name the node that still holds the queue back: %v", rep.Violations)
	}
}

// A counter that still counts a finished task is a stale index entry, which
// listings skip: worth a note, not a violation.
func TestCheck_StaleCounterIsANote(t *testing.T) {
	r := validRun()
	r.eachNode(func(n *NodeState) { n.Queues[cmdMain] = QueueStats{Ready: 1, DLQ: 1} })
	rep := checkRun(r)
	if !rep.OK() {
		t.Fatalf("a stale counter was reported as a violation: %v", rep.Violations)
	}
	if len(rep.Notes) != 3 || rep.Notes[0].Kind != NoteStaleCounter || !strings.Contains(rep.Notes[0].Detail, "1 ready") {
		t.Fatalf("want one note per node about the stale counter, got %v", rep.Notes)
	}
}

func TestCheck_AStoreThatWentBackInTime(t *testing.T) {
	r := validRun()
	// n2 had returned the schedule after slot 9; 300 ms later it returns
	// it after slot 1.
	r.fired(9700, 1, "s-1")
	rep := checkRun(r)
	wantViolation(t, rep, i8, "store-went-back")
	if !strings.Contains(rep.Violations[0].Detail, "n2 returned") {
		t.Fatalf("the violation does not name n2: %v", rep.Violations)
	}
	// A store can go back to before the schedule's first slot.
	blank := validRun()
	blank.fired(9700, 0, "")
	blank.ops[len(blank.ops)-1].Schedule.LastRunAt = time.Time{}
	rep = checkRun(blank)
	wantViolation(t, rep, i8, "store-went-back")
	if !strings.Contains(rep.Violations[0].Detail, "no slot at all") {
		t.Fatalf("want a store with no slot, got %v", rep.Violations)
	}
	// So can what it holds of the other schedule.
	other := validRun().caughtUp(9700, catchUpTasks()[:3]...)
	rep = checkRun(other)
	wantViolation(t, rep, i8, "store-went-back")
	if len(rep.Violations) != 1 || !strings.Contains(rep.Violations[0].Detail, "n2 returned the schedule of "+cmdCatchUp) {
		t.Fatalf("want one violation that names n2 and the schedule, got %v", rep.Violations)
	}
	// Another node that merely lags behind is not a store going backwards.
	lagging := validRun()
	lagging.fired(9700, 1, "s-1")
	lagging.ops[len(lagging.ops)-1].Node = "n3"
	if rep := checkRun(lagging); !rep.OK() || len(rep.Notes) != 0 {
		t.Fatalf("a node that lags was reported: %v %v", rep.Violations, rep.Notes)
	}
}

// Every request of the workload is valid, so a fault of the cluster must not
// be answered as a mistake of the client, nor as a failure that says nothing.
func TestCheck_I9_ValidRequestRefused(t *testing.T) {
	answered := func(status int, code string) Report {
		r := validRun()
		r.create(5000, 5010, Unknown, Op{Logical: "q"}, nil)
		last := &r.ops[len(r.ops)-1]
		last.Status, last.Error = status, code
		return checkRun(r)
	}
	for status, text := range map[int]string{400: "raft apply: leadership lost while committing log", 500: "internal"} {
		rep := answered(status, text)
		wantViolation(t, rep, i9, "valid-request-refused")
		if len(rep.Violations) != 1 || !strings.Contains(rep.Violations[0].Detail, "1 valid requests") || !strings.Contains(rep.Violations[0].Detail, text) {
			t.Errorf("status %d: want one violation that quotes the answer, got %v", status, rep.Violations)
		}
	}
	for status, code := range map[int]string{502: "leader_forward_interrupted", 503: "leader_unavailable", 504: "outcome_unknown"} {
		if rep := answered(status, code); !rep.OK() {
			t.Errorf("status %d %s says what happened and was reported: %v", status, code, rep.Violations)
		}
	}
}

// The server said that it wrote nothing, yet the task exists.
func TestCheck_I9_RefusedCreateMadeATask(t *testing.T) {
	r := validRun()
	ghost := task("u-q", cmdMain, "q", 5005)
	r.create(5000, 5010, NotWritten, Op{Logical: "q"}, nil)
	r.create(5020, 5030, NotWritten, Op{Logical: "q"}, nil)
	r.claim(5100, 5120, "w1", "d-q", ghost, 1)
	r.result(5200, 5220, Ack, "w1", "d-q", "u-q", StatusCompleted, "tok-q")
	r.finish(ghost, StatusCompleted, 1, "tok-q")
	rep := checkRun(r)
	wantViolation(t, rep, i9, "refused-create-made-a-task")
	if len(rep.Violations) != 1 || rep.Violations[0].Task != "u-q" {
		t.Fatalf("want one violation about u-q, got %v", rep.Violations)
	}

	// A third copy that nobody knows the outcome of may have made it.
	r.create(5040, 5090, Unknown, Op{Logical: "q"}, nil)
	if rep := checkRun(r); !rep.OK() {
		t.Fatalf("a task that a copy of the create may have made was reported: %v", rep.Violations)
	}
}

// withDelivery adds to the valid run a task that waits since 6310 ms and is claimed
// from start to end. The server stamps the lease half way. The main queue of the
// valid run certainly is paused from 6520 to 7500 ms.
func withDelivery(command string, start, end int) *run {
	r := validRun()
	extra := task("u-x", command, "x", 6310)
	r.create(6300, 6320, Ack, Op{Logical: "x", Command: command}, &extra)
	r.claim(start, end, "w2", "d-x", extra, 1)
	r.result(end+10, end+30, Ack, "w2", "d-x", "u-x", StatusCompleted, "tok-x")
	return r.finish(extra, StatusCompleted, 1, "tok-x")
}

func TestCheck_I10_PausedQueueDelivered(t *testing.T) {
	delivered := func(command string, start, end int) Report { return checkRun(withDelivery(command, start, end)) }
	for name, tc := range map[string]struct {
		command    string
		start, end int
	}{
		"sent and answered in the pause":     {cmdMain, 6530, 6550},
		"sent before and leased in it":       {cmdMain, 6400, 6900},
		"leased in it and answered after it": {cmdMain, 6600, 8000},
	} {
		rep := delivered(tc.command, tc.start, tc.end)
		wantViolation(t, rep, i10, "paused-queue-delivered")
		if len(rep.Violations) != 1 || rep.Violations[0].Task != "u-x" || !strings.Contains(rep.Violations[0].Detail, "d-x") {
			t.Errorf("%s: want one violation about the delivery, got %v", name, rep.Violations)
		}
	}
	for name, tc := range map[string]struct {
		command    string
		start, end int
	}{
		"leased before the pause and answered in it": {cmdMain, 6400, 6600},
		"sent in the pause and leased after it":      {cmdMain, 7000, 8100},
		"from another queue":                         {cmdDedup, 6800, 6820},
	} {
		if rep := delivered(tc.command, tc.start, tc.end); !rep.OK() {
			t.Errorf("a delivery %s was reported: %v", name, rep.Violations)
		}
	}
}

// With several shards a queue that is paused from 6520 to 7500 ms hands out nothing
// while one node leads them all. With one shard it never does.
func TestCheck_I10_OneLeaderOfSeveralShards(t *testing.T) {
	type span struct{ from, to int }
	throughout := span{6000, 8000}
	for name, tc := range map[string]struct {
		shards int
		led    []span
		claim  span
		broken bool
	}{
		"right after the pause, with one shard":                      {1, nil, span{6521, 6541}, true},
		"right after the pause, and the shards have several leaders": {4, nil, span{6521, 6541}, false},
		"right after the pause, and one node leads them all later":   {4, []span{{6600, 7400}}, span{6521, 6541}, false},
		"right after the pause, and one node leads them all":         {4, []span{throughout}, span{6521, 6541}, true},
		"under a leader of all shards that came after the pause":     {4, []span{{6600, 7400}}, span{6601, 6621}, true},
		"sent before one node led them all, and leased by it":        {4, []span{{6600, 7400}}, span{6400, 7100}, true},
		"after an election":                             {4, []span{{6000, 6800}, {7000, 7400}}, span{6801, 6821}, false},
		"answered after an election":                    {4, []span{{6000, 6800}}, span{6790, 6810}, false},
		"under the next leader of all shards":           {4, []span{{6000, 6800}, {7000, 7400}}, span{7001, 7021}, true},
		"before the pause, and one node leads them all": {4, []span{throughout}, span{6400, 6420}, false},
		"after the pause, and one node leads them all":  {4, []span{throughout}, span{7560, 7580}, false},
	} {
		r, opt := withDelivery(cmdMain, tc.claim.from, tc.claim.to), bothSchedules()
		for _, led := range tc.led {
			r.oneLeader(led.from, led.to)
		}
		opt.Shards = tc.shards
		rep := Check(r.ops, r.final, opt)
		if !tc.broken {
			if !rep.OK() {
				t.Errorf("a delivery %s was reported: %v", name, rep.Violations)
			}
			continue
		}
		if len(rep.Violations) != 1 || rep.Violations[0].Rule != "paused-queue-delivered" || rep.Violations[0].Task != "u-x" {
			t.Errorf("a delivery %s: want one violation about it, got %v", name, rep.Violations)
		}
	}
	// Only the leader of the first shard answers a request to pause, so a pause must
	// not be lost whoever leads the others.
	lost, opt := validRun().pauseQueue(3000, 3020, cmdTick, 3010).pauseQueue(4000, 4020, cmdTick, 4010), bothSchedules()
	opt.Shards = 4
	wantViolation(t, Check(lost.ops, lost.final, opt), i10, "acknowledged-pause-lost")
}

// A pause that ends by itself: the request that should confirm it begins a new
// one. Only a resume can explain that, and one with an unknown outcome explains
// it whenever it was sent.
func TestCheck_I10_AcknowledgedPauseLost(t *testing.T) {
	pausedTwice := func(resume func(r *run)) Report {
		r := validRun()
		resume(r)
		r.pauseQueue(3000, 3020, cmdTick, 3010)
		r.pauseQueue(4000, 4020, cmdTick, 4010)
		return checkRun(r)
	}
	for name, resume := range map[string]func(r *run){
		"no resume":                     func(*run) {},
		"a resume of another queue":     func(r *run) { r.resumeQueue(3500, 3520, Ack, cmdMain) },
		"a resume that wrote nothing":   func(r *run) { r.resumeQueue(3500, 3520, NotWritten, cmdTick) },
		"a resume before the pause":     func(r *run) { r.resumeQueue(2900, 2920, Ack, cmdTick) },
		"a resume after the next pause": func(r *run) { r.resumeQueue(4100, 4120, Unknown, cmdTick) },
	} {
		rep := pausedTwice(resume)
		wantViolation(t, rep, i10, "acknowledged-pause-lost")
		if len(rep.Violations) != 1 || !strings.Contains(rep.Violations[0].Detail, cmdTick) {
			t.Errorf("%s: want one violation about %s, got %v", name, cmdTick, rep.Violations)
		}
	}
	for name, resume := range map[string]func(r *run){
		"a resume in between":            func(r *run) { r.resumeQueue(3500, 3520, Ack, cmdTick) },
		"a resume nobody knows about":    func(r *run) { r.resumeQueue(3500, 3520, Unknown, cmdTick) },
		"an old resume that arrives now": func(r *run) { r.resumeQueue(2000, 2900, Unknown, cmdTick) },
	} {
		if rep := pausedTwice(resume); !rep.OK() {
			t.Errorf("%s explains the new pause, and it was reported: %v", name, rep.Violations)
		}
	}
}

func TestViolation_TasksListsEveryTaskInvolved(t *testing.T) {
	r := validRun()
	twin := task("u-a2", cmdMain, "a", 3260)
	r.finish(twin, StatusCompleted, 1, "")
	var found *Violation
	rep := checkRun(r)
	for i := range rep.Violations {
		if rep.Violations[i].Rule == "create-made-two-tasks" {
			found = &rep.Violations[i]
		}
	}
	if found == nil || len(found.Tasks()) != 2 || found.Tasks()[0] != "t-a" || found.Tasks()[1] != "u-a2" {
		t.Fatalf("want a violation that involves t-a and u-a2, got %+v", rep.Violations)
	}
	if got := (Violation{Invariant: i6}).Tasks(); got != nil {
		t.Fatalf("a violation about no task lists %v", got)
	}
}

func TestViolation_String(t *testing.T) {
	with := Violation{Invariant: i1, Rule: "acked-task-missing", Task: "t-a", Detail: "gone"}.String()
	if with != "I1 acked-task-missing: task t-a: gone" {
		t.Fatalf("String() = %q", with)
	}
	without := Violation{Invariant: i6, Rule: "no-write-after-fault", Detail: "stuck"}.String()
	if without != "I6 no-write-after-fault: stuck" {
		t.Fatalf("String() = %q", without)
	}
}
