package chaos

import (
	"slices"
	"testing"
)

// loss is a backup that was asked for at second 3 and began to arrive 20 ms later.
// The cluster ended at second 5.
var loss = Loss{Asked: at(3000), Begun: at(3020), Ended: at(5000)}

func TestLoss_After(t *testing.T) {
	tests := map[string]struct {
		start, end int
		outcome    Outcome
		// want is the outcome in the history after the loss, or empty when the
		// operation is left out.
		want Outcome
	}{
		"answered before the request for the backup":     {2900, 2999, Ack, Ack},
		"answered while the backup was taken":            {2900, 3010, Ack, Unknown},
		"sent and answered while the backup was taken":   {3005, 3010, Ack, Unknown},
		"sent before the backup and answered after":      {2900, 3900, Ack, Unknown},
		"sent while the backup was taken":                {3010, 3900, Ack, Unknown},
		"refused while the backup was taken":             {2900, 3010, Rejected, Rejected},
		"not written while the backup was taken":         {2900, 3010, NotWritten, NotWritten},
		"sent before and never answered":                 {2900, 6900, Unknown, Unknown},
		"sent and answered after the backup":             {3021, 4999, Ack, ""},
		"sent and refused after the backup":              {3021, 4999, Rejected, ""},
		"sent after the backup and not answered":         {4000, 5001, Unknown, Unknown},
		"sent to a cluster that was gone":                {5001, 5002, Unknown, Unknown},
		"sent to the restored cluster and acknowledged":  {7000, 7010, Ack, Ack},
		"sent to the restored cluster, which refused it": {7000, 7010, Rejected, Rejected},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ops := []Op{{Kind: KindCreate, Start: at(tt.start), End: at(tt.end), Outcome: tt.outcome}}
			after := loss.After(ops)
			switch {
			case tt.want == "" && len(after) != 0:
				t.Fatalf("it is still there: %+v", after)
			case tt.want != "" && (len(after) != 1 || after[0].Outcome != tt.want):
				t.Fatalf("got %+v, want the outcome %s", after, tt.want)
			}
			if ops[0].Outcome != tt.outcome {
				t.Fatalf("the history itself has changed: %+v", ops[0])
			}
		})
	}
}

// restoredRun is a cluster that was lost and restored. Everything up to the backup
// is that of validRun, whose tasks were finished by then. Then a task is created and
// lost, one that waited at the backup is finished and is finished again after the
// restore, and one is created while the backup was taken.
func restoredRun() (r *run, waited, lost, between Task) {
	r = newRun()
	waited = task("u-waited", cmdMain, "waited", 2010)
	lost = task("u-lost", cmdMain, "lost", 4010)
	between = task("u-between", cmdMain, "between", 3015)
	r.create(100, 120, Ack, Op{Logical: "b", IdemKey: "i-b"}, &taskIdem)
	r.worked(500, taskIdem)
	r.create(2000, 2020, Ack, Op{Logical: "waited"}, &waited)
	r.create(3010, 3030, Ack, Op{Logical: "between"}, &between)
	r.fault(3500, 3510, "kill", "n2")
	r.create(4000, 4020, Ack, Op{Logical: "lost"}, &lost)
	r.claim(4100, 4120, "w1", "d-old", waited, 1)
	r.result(4200, 4220, Ack, "w1", "d-old", waited.ID, StatusCompleted, "tok-old")

	r.fault(6000, 6010, "restore", "n1")
	probe := taskProbe
	r.create(6100, 6120, Ack, Op{Logical: "p"}, &probe)
	r.worked(6200, probe)
	r.claim(6300, 6320, "w2", "d-new", waited, 1)
	r.result(6400, 6420, Ack, "w2", "d-new", waited.ID, StatusCompleted, "tok-new")
	r.finish(waited, StatusCompleted, 1, "tok-new")
	return r, waited, lost, between
}

func TestLoss_ARestoredClusterAgreesWithTheHistoryAfterTheLoss(t *testing.T) {
	r, waited, lost, between := restoredRun()
	if rep := Check(loss.After(r.ops), r.final, DefaultOptions()); !rep.OK() {
		t.Fatalf("a restored cluster was rejected: %v", rep.Violations)
	}
	// The same state is wrong for a cluster that was never lost.
	rep := Check(r.ops, r.final, DefaultOptions())
	for task, rule := range map[string]string{
		lost.ID: "acked-task-missing", between.ID: "acked-task-missing", waited.ID: "delivered-after-finish",
	} {
		if !slices.ContainsFunc(rep.Violations, func(v Violation) bool { return v.Task == task && v.Rule == rule }) {
			t.Errorf("no %s for task %s without the loss: %v", rule, task, rep.Violations)
		}
	}
}

func TestLoss_WhatWasAcknowledgedBeforeTheBackupIsHeldAgainstTheRestoredCluster(t *testing.T) {
	check := func(r *run) Report { return Check(loss.After(r.ops), r.final, DefaultOptions()) }

	t.Run("a task is missing", func(t *testing.T) {
		r, waited, _, _ := restoredRun()
		r.eachNode(func(n *NodeState) {
			delete(n.Tasks, waited.ID)
			delete(n.Results, waited.ID)
		})
		wantViolation(t, check(r), i1, "acked-task-missing")
	})
	t.Run("a finished task is delivered again", func(t *testing.T) {
		r, _, _, _ := restoredRun()
		r.claim(6500, 6520, "w2", "d-again", taskIdem, 2)
		wantViolation(t, check(r), i1, "delivered-after-finish")
	})
	t.Run("a create is answered with another task", func(t *testing.T) {
		r, _, _, _ := restoredRun()
		second := task("u-b2", cmdMain, "b", 6510)
		r.create(6500, 6520, Ack, Op{Logical: "b", IdemKey: "i-b"}, &second)
		r.worked(6600, second)
		wantViolation(t, check(r), i3, "idempotency-key-two-tasks")
	})
	t.Run("a lease that stood at the backup is broken", func(t *testing.T) {
		r, _, _, _ := restoredRun()
		held := task("u-held", cmdMain, "held", 2700)
		r.create(2690, 2710, Ack, Op{Logical: "held"}, &held)
		r.claim(2900, 2920, "w1", "d-held", held, 1)
		r.ops[len(r.ops)-1].LeaseSeconds = 60
		r.claim(6500, 6520, "w2", "d-taken", held, 2)
		r.result(6600, 6620, Ack, "w2", "d-taken", held.ID, StatusCompleted, "tok-taken")
		r.finish(held, StatusCompleted, 2, "tok-taken")
		wantViolation(t, check(r), i2, "delivered-under-valid-lease")
	})
	t.Run("no write after the restore", func(t *testing.T) {
		r, _, _, _ := restoredRun()
		r.fault(9000, 9010, "restart", "n1")
		wantViolation(t, check(r), i6, "no-write-after-fault")
	})
}
