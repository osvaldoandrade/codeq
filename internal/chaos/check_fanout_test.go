package chaos

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// The topics of the run with messages: one that always has subscriptions, and one
// that has none at first.
const (
	topicBusy  = "fan"
	topicQuiet = "few"
)

// What the messages of the run say of themselves, and what a filter asks for.
var (
	takesOdd  = map[string]string{"parity": "odd"}
	takesEven = map[string]string{"parity": "even"}
)

// letter is a message of the run with topics: its key, the ID that the server knows
// it by, and what the filters look at.
type letter struct {
	key, topic, id string
	metadata       map[string]string
}

// Messages of the run with topics.
var (
	letterBoth     = letter{"fa", topicBusy, "m-fa", takesOdd}
	letterEven     = letter{"fb", topicBusy, "m-fb", takesEven}
	letterWider    = letter{"fc", topicBusy, "m-fc", takesEven}
	letterRetried  = letter{"fd", topicBusy, "m-fd", takesOdd}
	letterRefused  = letter{"fe", topicBusy, "m-fe", takesEven}
	letterUnnamed  = letter{"fg", topicBusy, "srv-g", takesEven}
	letterNamedBy  = letter{"fh", topicBusy, "srv-h", takesOdd}
	letterNarrower = letter{"fi", topicBusy, "m-fi", takesEven}
	letterNobody   = letter{"fj", topicQuiet, "m-fj", takesEven}
)

// copyFor is the task of the message for a subscription, created at ms together
// with the tasks for the recipients.
func (l letter) copyFor(name string, created int, recipients string) Task {
	t := task(queueOf(l.id, name), queueOf(l.topic, name), "", created)
	t.Message, t.MessageID, t.Subscription, t.Recipients = l.key, l.id, name, recipients
	return t
}

func (r *run) subscribe(start, end int, outcome Outcome, topic, name string, filter map[string]string) *run {
	return r.add(Op{Kind: KindSubscribe, Client: "subscriber", Node: "n1", Start: at(start), End: at(end), Outcome: outcome, Topic: topic, Subscription: name, Filter: filter})
}

func (r *run) unsubscribe(start, end int, outcome Outcome, topic, name string) *run {
	return r.add(Op{Kind: KindUnsubscribe, Client: "subscriber", Node: "n1", Start: at(start), End: at(end), Outcome: outcome, Topic: topic, Subscription: name})
}

// publish records a publish that named its message. An acknowledged one was
// answered with a task for each of the subscriptions, and any other one with the ID
// of the message at most.
func (r *run) publish(start, end int, outcome Outcome, l letter, subscriptions ...string) *run {
	op := Op{
		Kind: KindPublish, Client: "publisher-1", Node: "n2", Start: at(start), End: at(end), Outcome: outcome,
		Logical: l.key, Topic: l.topic, MessageID: l.id, Metadata: l.metadata,
	}
	switch outcome {
	case Ack:
		op.Status, op.Published = 202, &Published{MessageID: l.id}
		for _, name := range subscriptions {
			op.Published.Tasks = append(op.Published.Tasks, Copy{Subscription: name, ID: queueOf(l.id, name)})
		}
	case NotWritten:
		op.Status, op.Error = 503, "leader_unavailable"
	default:
		op.Status, op.Error, op.Published = 504, "leader_forward_timeout", &Published{MessageID: l.id}
	}
	return r.add(op)
}

// stored puts the tasks of a message into the queues of the recipients, at ms, and
// has workers finish them. The recipients are written as a task records them.
func (r *run) stored(l letter, created int, recipients string) *run {
	for i, name := range strings.FieldsFunc(recipients, func(c rune) bool { return c == ',' || c == '|' }) {
		r.worked(created+50+10*i, l.copyFor(name, created, recipients))
	}
	return r
}

// fannedRun is the valid run with topics that have subscriptions. It breaks no
// invariant either. It has, once each: a message for two subscriptions that is
// published again, one that a filter keeps from a subscription, a subscription that
// comes later and gets the next message and nothing of a repeat, a publish that
// finds no leader at first, a message that every node refuses, two that leave their
// ID to the server, of which one hears it from an error answer, a subscription that
// is deleted, and a message to a topic that has no subscription yet.
func fannedRun() *run {
	r := validRun()
	r.subscribe(20_100, 20_120, Ack, topicBusy, "first", nil)
	r.subscribe(20_130, 20_150, Ack, topicBusy, "odd", takesOdd)

	r.publish(20_300, 20_320, Ack, letterBoth, "first", "odd")
	r.stored(letterBoth, 20_310, "first,odd")
	r.publish(20_500, 20_520, Ack, letterBoth, "first", "odd")

	r.publish(20_600, 20_620, Ack, letterEven, "first")
	r.stored(letterEven, 20_610, "first")

	// A subscription that was acknowledged before a publish gets the message. The
	// repeat of an earlier one finds the same recipients as before.
	r.subscribe(21_000, 21_020, Ack, topicBusy, "late", nil)
	r.publish(21_100, 21_120, Ack, letterWider, "first", "late")
	r.stored(letterWider, 21_110, "first,late")
	r.publish(21_300, 21_320, Ack, letterBoth, "first", "odd")

	r.publish(21_400, 21_420, NotWritten, letterRetried)
	r.publish(21_450, 21_470, Ack, letterRetried, "first", "late", "odd")
	r.stored(letterRetried, 21_460, "first,late,odd")

	r.publish(21_600, 21_620, NotWritten, letterRefused)
	r.publish(21_650, 21_670, NotWritten, letterRefused)

	// The server chooses the ID. One publisher gets it with the tasks, and the
	// other one with an error, after which it repeats the message under it.
	r.publish(21_800, 21_820, Ack, letterUnnamed, "first", "late")
	r.op(KindPublish, 21_800).MessageID = ""
	r.stored(letterUnnamed, 21_810, "first,late")
	r.publish(22_000, 22_020, Unknown, letterNamedBy)
	r.op(KindPublish, 22_000).MessageID = ""
	r.publish(22_100, 22_120, Ack, letterNamedBy, "first", "late", "odd")
	r.stored(letterNamedBy, 22_010, "first,late,odd")

	// A subscription is not deleted while a task waits for it, and then it is.
	r.unsubscribe(22_300, 22_320, Rejected, topicBusy, "late")
	r.unsubscribe(22_400, 22_420, Ack, topicBusy, "late")
	r.publish(22_500, 22_520, Ack, letterNarrower, "first")
	r.stored(letterNarrower, 22_510, "first")

	// A message that reaches nobody leaves nothing, so its ID is free: when the
	// topic has a subscription, the repeat is a message of its own.
	r.publish(22_600, 22_620, Ack, letterNobody)
	r.subscribe(22_700, 22_720, Ack, topicQuiet, "only", nil)
	r.publish(22_800, 22_820, Ack, letterNobody, "only")
	r.stored(letterNobody, 22_810, "only")
	return r
}

func TestCheck_MessagesThatArriveBreakNothing(t *testing.T) {
	r := fannedRun()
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

// answer returns what the publish that was sent at ms was answered with.
func (r *run) answer(ms int) *Published { return r.op(KindPublish, ms).Published }

// forge puts a task of a message into the queue of a subscription, where a worker
// finishes it, as a server would leave it that stored it where it does not belong.
func (r *run) forge(l letter, name string, created int, recipients string) *run {
	return r.worked(created+50, l.copyFor(name, created, recipients))
}

// Each case is a server that breaks what docs/subscriptions.md promises in one way.
func TestCheck_I14_ABrokenFanOut(t *testing.T) {
	cases := []struct {
		name, rule, task string
		// also lists the invariants that such a server breaks as well.
		also []string
		harm func(r *run)
	}{
		{
			name: "an acknowledged task is on no node", rule: "message-copy-missing", task: "m-fa:odd",
			harm: func(r *run) {
				r.eachNode(func(n *NodeState) { delete(n.Tasks, "m-fa:odd"); delete(n.Results, "m-fa:odd") })
			},
		},
		{
			name: "an acknowledged task is missing on one node", rule: "message-copy-missing", task: "m-fc:late", also: []string{i7},
			harm: func(r *run) {
				delete(r.final.Nodes[1].Tasks, "m-fc:late")
				delete(r.final.Nodes[1].Results, "m-fc:late")
			},
		},
		{
			name: "the answer is about another message", rule: "publish-answered-other-message",
			harm: func(r *run) { r.answer(20_600).MessageID = "m-fa" },
		},
		{
			name: "the answer names a task that is not the one of its subscription", rule: "publish-answered-other-message", task: "m-fb:odd",
			harm: func(r *run) { r.answer(20_600).Tasks[0].ID = "m-fb:odd" },
		},
		{
			name: "the answer names a subscription twice", rule: "publish-answered-other-message", task: "m-fb:first",
			harm: func(r *run) { r.answer(20_600).Tasks = append(r.answer(20_600).Tasks, r.answer(20_600).Tasks[0]) },
		},
		{
			name: "a repeat is answered with fewer tasks", rule: ruleAnswerChanged,
			harm: func(r *run) { r.answer(21_300).Tasks = r.answer(21_300).Tasks[:1] },
		},
		{
			name: "a repeat is answered as if nobody had the message", rule: ruleAnswerChanged,
			harm: func(r *run) { r.answer(20_500).Tasks = nil },
		},
		{
			name: "a repeat gives the message to a subscription that came later", rule: "late-subscription-got-message", task: "m-fa:late",
			harm: func(r *run) {
				r.answer(21_300).Tasks = []Copy{{"first", "m-fa:first"}, {"late", "m-fa:late"}, {"odd", "m-fa:odd"}}
				r.forge(letterBoth, "late", 21_310, "first,late,odd")
			},
		},
		{
			name: "a repeat that nobody answered does the same", rule: "late-subscription-got-message", task: "m-fa:late",
			harm: func(r *run) {
				r.op(KindPublish, 21_300).Outcome = Unknown
				r.forge(letterBoth, "late", 21_310, "first,odd")
			},
		},
		{
			name: "a task for a subscription that nobody asked for", rule: "late-subscription-got-message", task: "m-fb:ghost",
			harm: func(r *run) { r.forge(letterEven, "ghost", 20_610, "first") },
		},
		{
			name: "a subscription that was acknowledged before gets nothing", rule: "subscription-left-out",
			harm: func(r *run) {
				r.answer(21_100).Tasks = r.answer(21_100).Tasks[:1]
				r.lose("m-fc:late")
				r.eachNode(func(n *NodeState) {
					alone := n.Tasks["m-fc:first"]
					alone.Recipients = "first"
					n.Tasks["m-fc:first"] = alone
				})
			},
		},
		{
			name: "a message that reaches nobody although somebody subscribed", rule: "subscription-left-out",
			harm: func(r *run) {
				r.op(KindSubscribe, 22_700).Start, r.op(KindSubscribe, 22_700).End = at(22_400), at(22_420)
			},
		},
		{
			name: "a filter lets a message through that it does not take", rule: "message-against-filter", task: "m-fb:odd",
			harm: func(r *run) {
				r.answer(20_600).Tasks = append(r.answer(20_600).Tasks, Copy{"odd", "m-fb:odd"})
				r.forge(letterEven, "odd", 20_610, "first,odd")
				r.eachNode(func(n *NodeState) {
					with := n.Tasks["m-fb:first"]
					with.Recipients = "first,odd"
					n.Tasks["m-fb:first"] = with
				})
			},
		},
		{
			name: "a part of a message that nobody acknowledged", rule: "message-stored-in-part", task: "m-fd:first",
			harm: func(r *run) {
				r.op(KindPublish, 21_450).Outcome = Unknown
				r.lose("m-fd:odd")
			},
		},
		{
			name: "one shard says that a message is incomplete", rule: "message-stored-in-part",
			harm: func(r *run) {
				half := r.op(KindPublish, 21_400)
				half.Outcome, half.Error, half.Published = Unknown, codePublishIncomplete, &Published{MessageID: "m-fd"}
			},
		},
		{
			name: "a message under two IDs", rule: "message-published-twice", task: "srv-h:first",
			harm: func(r *run) {
				again := letterNamedBy
				again.id = "srv-h2"
				r.forge(again, "first", 22_110, "first")
			},
		},
		{
			name: "a task that says it is for another subscription", rule: "copy-mislabelled", task: "m-fi:first",
			harm: func(r *run) {
				r.eachNode(func(n *NodeState) {
					other := n.Tasks["m-fi:first"]
					other.Subscription = "odd"
					n.Tasks["m-fi:first"] = other
				})
			},
		},
		{
			name: "a task in the queue of another topic", rule: "copy-mislabelled", task: "m-fi:first",
			harm: func(r *run) {
				r.eachNode(func(n *NodeState) {
					other := n.Tasks["m-fi:first"]
					other.Command = queueOf(topicQuiet, "first")
					n.Tasks["m-fi:first"] = other
				})
			},
		},
		{
			name: "a repeat finds nothing once the only subscription is deleted", rule: ruleForgotten,
			harm: func(r *run) {
				r.unsubscribe(23_000, 23_020, Ack, topicQuiet, "only")
				r.publish(23_100, 23_120, Ack, letterNobody)
			},
		},
		{
			name: "and then a repeat is a message for whoever is subscribed", rule: ruleForgotten, task: "m-fj:next",
			harm: func(r *run) {
				r.unsubscribe(23_000, 23_020, Ack, topicQuiet, "only")
				r.subscribe(23_200, 23_220, Ack, topicQuiet, "next", nil)
				r.publish(23_300, 23_320, Ack, letterNobody, "next")
				r.stored(letterNobody, 23_310, "next")
			},
		},
		{
			name: "a task that the answer does not name", rule: "task-outside-the-answer", task: "m-fc:extra",
			harm: func(r *run) {
				// Nobody knows whether the subscription was there in time.
				r.subscribe(21_090, 21_130, Unknown, topicBusy, "extra", nil)
				r.forge(letterWider, "extra", 21_110, "extra,first,late")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := fannedRun()
			tc.harm(r)
			rep := checkRun(r)
			wantViolation(t, rep, i14, tc.rule, tc.also...)
			if !hasViolation(rep, tc.rule, tc.task) {
				t.Fatalf("want %s about %q, got %v", tc.rule, tc.task, rep.Violations)
			}
		})
	}
}

// hasViolation reports whether the report has a violation of the rule that is about
// the task, or about none when task is empty.
func hasViolation(rep Report, rule, task string) bool {
	for _, v := range rep.Violations {
		if v.Rule == rule && v.Task == task {
			return true
		}
	}
	return false
}

// A server that says that it wrote nothing has to have written nothing, and the
// publishes of the workload ask for nothing that a server could refuse.
func TestCheck_I9_APublishThatWasRefused(t *testing.T) {
	r := fannedRun()
	r.forge(letterRefused, "first", 21_610, "first")
	rep := checkRun(r)
	wantViolation(t, rep, i9, "refused-publish-made-a-task")
	if len(rep.Violations) != 1 || rep.Violations[0].Task != "m-fe:first" {
		t.Fatalf("want the one violation about m-fe:first, got %v", rep.Violations)
	}

	// One copy that may have arrived is enough for the task to be there.
	r.op(KindPublish, 21_650).Outcome = Unknown
	if rep := checkRun(r); !rep.OK() {
		t.Fatalf("a publish with an unknown outcome may have stored the message: %v", rep.Violations)
	}

	r = fannedRun()
	conflict := r.op(KindPublish, 21_600)
	conflict.Outcome, conflict.Status, conflict.Error = Rejected, 409, "task_id_conflict"
	wantViolation(t, checkRun(r), i9, "valid-publish-refused")

	// A cluster that does not publish yet refuses in its own way.
	conflict.Status, conflict.Error = 503, featureUnavailable
	if rep := checkRun(r); !rep.OK() {
		t.Fatalf("reported: %v", rep.Violations)
	}
}

// The first publish decides who gets a message. What the checker cannot know to be
// later than that, it does not report.
func TestCheck_I14_WhoGetsAMessageIsDecidedOnce(t *testing.T) {
	t.Run("a subscription whose creation nobody answered may have the message or not", func(t *testing.T) {
		r := fannedRun()
		r.op(KindSubscribe, 21_000).Outcome = Unknown
		r.answer(21_100).Tasks = r.answer(21_100).Tasks[:1]
		r.lose("m-fc:late")
		r.eachNode(func(n *NodeState) {
			alone := n.Tasks["m-fc:first"]
			alone.Recipients = "first"
			n.Tasks["m-fc:first"] = alone
		})
		if rep := checkRun(r); !rep.OK() {
			t.Fatalf("reported: %v", rep.Violations)
		}
	})
	t.Run("a subscription that somebody deletes meanwhile may get nothing", func(t *testing.T) {
		r := fannedRun()
		r.unsubscribe(22_090, 26_090, Unknown, topicBusy, "late")
		r.answer(22_100).Tasks = []Copy{{"first", "srv-h:first"}, {"odd", "srv-h:odd"}}
		r.lose("srv-h:late")
		r.eachNode(func(n *NodeState) {
			for _, id := range []string{"srv-h:first", "srv-h:odd"} {
				two := n.Tasks[id]
				two.Recipients = "first,odd"
				n.Tasks[id] = two
			}
		})
		if rep := checkRun(r); !rep.OK() {
			t.Fatalf("reported: %v", rep.Violations)
		}
	})
	t.Run("a subscription that came while a publish was under way may have the message or not", func(t *testing.T) {
		long := letter{"fx", topicBusy, "m-fx", takesEven}
		for _, with := range []bool{false, true} {
			r := fannedRun()
			r.publish(23_000, 24_000, Unknown, long)
			r.subscribe(23_100, 23_120, Ack, topicBusy, "extra", nil)
			if with {
				r.publish(24_100, 24_120, Ack, long, "extra", "first")
				r.stored(long, 23_150, "extra,first")
			} else {
				r.publish(24_100, 24_120, Ack, long, "first")
				r.stored(long, 23_050, "first")
			}
			if rep := checkRun(r); !rep.OK() {
				t.Fatalf("with a task for it: %t; reported: %v", with, rep.Violations)
			}
		}
	})
	t.Run("two publishes that were under way together have no order", func(t *testing.T) {
		r := fannedRun()
		// The one that reached nobody is answered after the one that found the
		// subscription.
		r.op(KindPublish, 22_600).End = at(22_900)
		if rep := checkRun(r); !rep.OK() {
			t.Fatalf("reported: %v", rep.Violations)
		}
		// Had it been answered with tasks, and sent after that, it would count.
		r.op(KindPublish, 22_800).Start, r.op(KindPublish, 22_800).End = at(22_750), at(22_770)
		r.op(KindPublish, 22_600).Start = at(22_780)
		wantViolation(t, checkRun(r), i14, ruleAnswerChanged)
	})
}

// The tasks of a message are tasks like any other, and the invariants for tasks hold
// for them: a repeat that stores one again creates a task twice, and one that no
// worker finishes is not finished.
func TestCheck_TheTasksOfAMessageAreTasks(t *testing.T) {
	r := fannedRun()
	r.eachNode(func(n *NodeState) {
		again := n.Tasks["m-fa:first"]
		again.CreatedAt = at(21_310)
		n.Tasks["m-fa:first"] = again
	})
	rep := checkRun(r)
	wantViolation(t, rep, i3, "task-created-twice")
	if len(rep.Violations) != 1 || rep.Violations[0].Task != "m-fa:first" {
		t.Fatalf("want the one violation about m-fa:first, got %v", rep.Violations)
	}

	r = fannedRun()
	waiting := letter{"fw", topicBusy, "m-fw", takesEven}
	r.publish(23_000, 23_020, Ack, waiting, "first")
	r.finish(waiting.copyFor("first", 23_010, "first"), StatusPending, 0, "")
	rep = checkRun(r)
	wantViolation(t, rep, i1, "task-not-finished")
	if len(rep.Violations) != 1 || rep.Violations[0].Task != "m-fw:first" {
		t.Fatalf("want the one violation about m-fw:first, got %v", rep.Violations)
	}
}

// With several shards the tasks of each shard are stored together, and a publish
// that fails between two shards is answered publish_incomplete. A repeat stores what
// is missing.
func TestCheck_I14_SeveralShards(t *testing.T) {
	shards := bothSchedules()
	shards.Shards = 3
	incomplete := func() *run {
		r := fannedRun()
		half := r.op(KindPublish, 21_400)
		half.Outcome, half.Error, half.Published = Unknown, codePublishIncomplete, &Published{MessageID: "m-fd"}
		r.eachNode(func(n *NodeState) {
			for _, id := range []string{"m-fd:first", "m-fd:late", "m-fd:odd"} {
				split := n.Tasks[id]
				split.Recipients = "first|late,odd"
				n.Tasks[id] = split
			}
		})
		return r
	}
	t.Run("a repeat completes the message", func(t *testing.T) {
		r := incomplete()
		if rep := Check(r.ops, r.final, shards); !rep.OK() {
			t.Fatalf("reported: %v", rep.Violations)
		}
	})
	t.Run("a message that nobody completed stays in part", func(t *testing.T) {
		r := incomplete()
		r.op(KindPublish, 21_450).Outcome = Unknown
		r.lose("m-fd:late").lose("m-fd:odd")
		if rep := Check(r.ops, r.final, shards); !rep.OK() {
			t.Fatalf("reported: %v", rep.Violations)
		}
	})
	t.Run("the tasks of one shard are not stored together", func(t *testing.T) {
		r := incomplete()
		r.op(KindPublish, 21_450).Outcome = Unknown
		r.lose("m-fd:odd")
		rep := Check(r.ops, r.final, shards)
		wantViolation(t, rep, i14, "message-stored-in-part")
		if !hasViolation(rep, "message-stored-in-part", "m-fd:late") {
			t.Fatalf("want the violation about m-fd:late, got %v", rep.Violations)
		}
	})
	t.Run("a repeat does not look for the task of a subscription that is gone", func(t *testing.T) {
		// The first publish stores the task of one shard. Its subscription is
		// deleted, and the repeat finds no task where it looks.
		r := incomplete()
		r.eachNode(func(n *NodeState) {
			for id, recipients := range map[string]string{"m-fd:late": "late|first,odd", "m-fd:first": "first,odd", "m-fd:odd": "first,odd"} {
				as := n.Tasks[id]
				as.Recipients = recipients
				n.Tasks[id] = as
			}
		})
		r.unsubscribe(21_430, 21_440, Ack, topicBusy, "late")
		r.answer(21_450).Tasks = []Copy{{"first", "m-fd:first"}, {"odd", "m-fd:odd"}}
		rep := Check(r.ops, r.final, shards)
		wantViolation(t, rep, i14, ruleForgotten)
		if len(rep.Violations) != 1 || rep.Violations[0].Task != "m-fd:late" {
			t.Fatalf("want the one violation about m-fd:late, got %v", rep.Violations)
		}
	})
	t.Run("a repeat does not name the task of a subscription that is gone", func(t *testing.T) {
		// The task of the subscription is alone on the last shard, and nothing that
		// the server finds on the others tells it that this one was stored.
		r := incomplete()
		r.unsubscribe(21_500, 21_520, Ack, topicBusy, "late")
		r.publish(21_550, 21_570, Ack, letterRetried, "first", "odd")
		rep := Check(r.ops, r.final, shards)
		wantViolation(t, rep, i14, ruleForgotten)
		if len(rep.Violations) != 1 {
			t.Fatalf("want one violation, got %v", rep.Violations)
		}
		// Had nobody deleted it, the answer would be wrong for another reason.
		r.op(KindUnsubscribe, 21_500).Outcome = Rejected
		wantViolation(t, Check(r.ops, r.final, shards), i14, ruleAnswerChanged)
	})
	t.Run("an acknowledged message lacks the tasks of a shard", func(t *testing.T) {
		r := incomplete()
		r.eachNode(func(n *NodeState) { delete(n.Tasks, "m-fd:first"); delete(n.Results, "m-fd:first") })
		wantViolation(t, Check(r.ops, r.final, shards), i14, "message-copy-missing")
	})
}

func TestSummarize_CountsTheMessages(t *testing.T) {
	tally := Summarize(fannedRun().ops, bothSchedules())
	if tally.Messages != 8 || tally.Repeated != 5 || tally.Nobody != 1 || tally.Copies != 15 || tally.Unpublished != 1 {
		t.Errorf("messages %d, repeated %d, to nobody %d, tasks %d, refused %d; want 8, 5, 1, 15, 1", tally.Messages, tally.Repeated, tally.Nobody, tally.Copies, tally.Unpublished)
	}
	if tally.Subscribed != 4 || tally.Unsubscribed != 1 || tally.Incomplete != 0 {
		t.Errorf("subscribed %d, unsubscribed %d, incomplete %d; want 4, 1, 0", tally.Subscribed, tally.Unsubscribed, tally.Incomplete)
	}
	r := fannedRun()
	half := r.op(KindPublish, 21_400)
	half.Outcome, half.Error = Unknown, codePublishIncomplete
	r.publish(23_000, 23_020, Unknown, letterRefused)
	r.op(KindPublish, 23_000).Error = codePublishIncomplete
	tally = Summarize(r.ops, bothSchedules())
	if tally.Incomplete != 2 || tally.Completed != 1 {
		t.Errorf("incomplete %d, completed %d; want 2, 1", tally.Incomplete, tally.Completed)
	}
	for _, want := range []string{
		"publish  ack 11, rejected 0, not written 2, unknown 3",
		"subscribe ack 4", "unsubscribe ack 1, rejected 1",
		"messages acknowledged: 8; published more than once: 5; refused every time: 0; publishes that reached no subscription: 1",
		"tasks of messages: 15; messages answered publish_incomplete: 2 (1 of them completed by a repeat); subscriptions added: 4, removed: 1",
	} {
		if !strings.Contains(tally.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, tally.String())
		}
	}
}
