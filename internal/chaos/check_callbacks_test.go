package chaos

import (
	"slices"
	"strings"
	"testing"
)

// called records a callback for a task and how the receiver answered it.
func (r *run) called(start int, outcome Outcome, taskID string, event Event) *run {
	return r.add(Op{Kind: KindCallback, Client: "receiver", Start: at(start), End: at(start + 1), Outcome: outcome, TaskID: taskID, Event: &event})
}

// event is what a callback says of a task that ended with status and token.
func event(id, kind, status, token string) Event {
	return Event{ID: id, Attempt: 1, Type: kind, Result: Result{Status: status, Token: token}, Digest: "body of " + id}
}

// callbacksKept is when the cluster of toldRun has begun to keep its callbacks.
const callbacksKept = 1_500

// toldRun is the run with cancels, in which some tasks have a webhook. It breaks
// no invariant either.
func toldRun() *run {
	r := cancelledRun()
	r.eachNode(func(n *NodeState) {
		for _, id := range []string{"t-a", "u-b", "u-c", "u-e", "u-f", "x-1", "x-3"} {
			t := n.Tasks[id]
			t.Webhook = "http://receiver/"
			n.Tasks[id] = t
		}
		// It ended before the cluster kept callbacks, and its callback was lost.
		early := n.Tasks["u-c"]
		early.UpdatedAt = at(1_110)
		n.Tasks["u-c"] = early
		// Nobody sent a result for a dead letter, and the nodes return one that says so.
		n.Results["u-e"] = Result{Status: StatusFailed, Token: "max attempts exceeded"}
	})
	r.called(3_500, Ack, "t-a", event("e-a", eventCompleted, StatusCompleted, "tok-a"))

	// A receiver that refuses the first copy, and one whose first answer is lost.
	r.called(3_600, Rejected, "u-b", event("e-b", eventCompleted, StatusCompleted, "tok-b"))
	r.called(4_700, Ack, "u-b", event("e-b", eventCompleted, StatusCompleted, "tok-b"))
	r.called(3_700, Unknown, "u-f", event("e-f", eventFailed, StatusFailed, "tok-f"))
	r.called(4_800, Ack, "u-f", event("e-f", eventFailed, StatusFailed, "tok-f"))

	// The leader is gone before it has noted that a callback was accepted.
	r.called(3_800, Ack, "u-e", event("e-e", eventDeadLettered, StatusFailed, "max attempts exceeded"))
	r.called(8_900, Ack, "u-e", event("e-e", eventDeadLettered, StatusFailed, "max attempts exceeded"))

	r.called(10_130, Ack, "x-1", event("e-x1", eventCancelled, StatusCancelled, "r-1"))
	r.called(11_430, Ack, "x-3", event("e-x3", eventCancelled, StatusCancelled, "tok-x3"))
	return r
}

func checkTold(r *run) Report {
	opt := bothSchedules()
	opt.CallbacksSince = at(callbacksKept)
	return Check(r.ops, r.final, opt)
}

func TestCheck_CallbacksThatArriveBreakNothing(t *testing.T) {
	if rep := checkTold(toldRun()); !rep.OK() || len(rep.Notes) != 0 {
		t.Fatalf("a valid run was rejected: %v %v", rep.Violations, rep.Notes)
	}
}

// Each case is a server that breaks the promise in one way.
func TestCheck_I13_ABrokenCallback(t *testing.T) {
	cases := []struct {
		name, rule, task string
		harm             func(r *run)
	}{
		{
			name: "none arrives", rule: "callback-lost", task: "t-a",
			harm: func(r *run) {
				r.ops = slices.DeleteFunc(r.ops, func(op Op) bool { return op.Kind == KindCallback && op.TaskID == "t-a" })
			},
		},
		{
			name: "a refused one is not sent again", rule: "callback-lost", task: "u-b",
			harm: func(r *run) { r.op(KindCallback, 4_700).Outcome = Rejected },
		},
		{
			name: "one without an answer is not sent again", rule: "callback-lost", task: "u-f",
			harm: func(r *run) { r.op(KindCallback, 4_800).Outcome = Unknown },
		},
		{
			name: "the next leader makes another event", rule: "callback-changed", task: "u-e",
			harm: func(r *run) { r.op(KindCallback, 8_900).Event.ID = "e-e-again" },
		},
		{
			name: "the next leader makes another body", rule: "callback-changed", task: "u-e",
			harm: func(r *run) { r.op(KindCallback, 8_900).Event.Digest = "another body" },
		},
		{
			name: "it has no ID", rule: "callback-untrue", task: "t-a",
			harm: func(r *run) { r.op(KindCallback, 3_500).Event.ID = "" },
		},
		{
			name: "it is another event", rule: "callback-untrue", task: "x-1",
			harm: func(r *run) { r.op(KindCallback, 10_130).Event.Type = eventCompleted },
		},
		{
			name: "a dead letter counts as a failure", rule: "callback-untrue", task: "u-e",
			harm: func(r *run) {
				for _, start := range []int{3_800, 8_900} {
					r.op(KindCallback, start).Event.Type = eventFailed
				}
			},
		},
		{
			name: "a failure counts as a dead letter", rule: "callback-untrue", task: "u-f",
			harm: func(r *run) {
				for _, start := range []int{3_700, 4_800} {
					r.op(KindCallback, start).Event.Type = eventDeadLettered
				}
			},
		},
		{
			name: "it tells of another status", rule: "callback-untrue", task: "t-a",
			harm: func(r *run) { r.op(KindCallback, 3_500).Event.Result.Status = StatusInProgress },
		},
		{
			name: "it tells of a result that was refused", rule: "callback-untrue", task: "t-a",
			harm: func(r *run) { r.op(KindCallback, 3_500).Event.Result.Token = "tok-dropped" },
		},
		{
			name: "it is about a task that is not there", rule: "callback-without-task", task: "u-gone",
			harm: func(r *run) {
				r.called(9_000, Ack, "u-gone", event("e-gone", eventCompleted, StatusCompleted, "tok-gone"))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := toldRun()
			tc.harm(r)
			rep := checkTold(r)
			wantViolation(t, rep, i13, tc.rule)
			if len(rep.Violations) != 1 || rep.Violations[0].Task != tc.task {
				t.Fatalf("want the one violation about %s, got %v", tc.task, rep.Violations)
			}
		})
	}
}

// A cluster that has not kept its callbacks up to the end has promised nothing.
func TestCheck_I13_NeedsAClusterThatKeepsCallbacks(t *testing.T) {
	r := toldRun()
	r.ops = slices.DeleteFunc(r.ops, func(op Op) bool { return op.Kind == KindCallback })
	if rep := checkRun(r); !rep.OK() {
		t.Fatalf("reported: %v", rep.Violations)
	}
	wantViolation(t, checkTold(r), i13, "callback-lost")
}

func TestSummarize_CountsWhoWasTold(t *testing.T) {
	tally := Summarize(toldRun().ops, bothSchedules())
	if tally.Told != 6 || tally.ToldLate != 2 || tally.ToldAgain != 1 {
		t.Errorf("told %d, late %d, again %d; want 6, 2, 1", tally.Told, tally.ToldLate, tally.ToldAgain)
	}
	for _, want := range []string{
		"callback ack 7, rejected 1, not written 0, unknown 1",
		"accepted a callback: 6 (2 of them not at the first attempt, 1 more than once)",
	} {
		if !strings.Contains(tally.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, tally.String())
		}
	}
}
