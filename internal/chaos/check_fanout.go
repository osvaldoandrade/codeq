package chaos

import (
	"slices"
	"strings"
	"time"
)

// codePublishIncomplete is the error code of a publish that has stored its message
// for some of its subscriptions only (docs/subscriptions.md, "Several shards").
const codePublishIncomplete = "publish_incomplete"

// message is what a run knows of one message that was published to a topic.
type message struct {
	// key is what every publish of the message has in its payload, and with it
	// every task that the message has become.
	key      string
	topic    string
	metadata map[string]string
	// publishes are the requests for it, in the order of the history.
	publishes []*Op
	// copies are the IDs of its tasks that anybody saw: a node at the end, or a
	// worker.
	copies []string
}

// subscription is what a run knows of one subscription of a topic. The workload
// asks for a name once: it never creates a subscription again that it has deleted.
type subscription struct {
	topic, name string
	filter      map[string]string
	// asked is when the first request for it was sent that the server did not
	// refuse. Before that it was not there. The zero time says that there was no
	// such request.
	asked time.Time
	// since is when the first of these requests was acknowledged. From then on
	// it is there until leaving, when the first request to delete it was sent
	// that the server did not refuse.
	since, leaving time.Time
}

// thereThrough reports whether the subscription certainly was there all the time
// between two instants.
func (s *subscription) thereThrough(from, to time.Time) bool {
	return !s.since.IsZero() && !s.since.After(from) && (s.leaving.IsZero() || s.leaving.After(to))
}

// accepts reports whether the subscription gets a message with this metadata.
func (s *subscription) accepts(metadata map[string]string) bool {
	for key, value := range s.filter {
		if got, has := metadata[key]; !has || got != value {
			return false
		}
	}
	return true
}

// fanOut is the part of a run that is about topics with subscriptions.
type fanOut struct {
	messages []*message
	// subs has the subscriptions by the command of their queues.
	subs map[string]*subscription
}

// queueOf is the command of the queue of a subscription.
func queueOf(topic, name string) string { return topic + ":" + name }

// subscriptionOf splits the command of the queue of a subscription.
func subscriptionOf(command string) (topic, name string) {
	topic, name, _ = strings.Cut(command, ":")
	return topic, name
}

// fanOut indexes the publishes, the changes of the subscriptions and the tasks
// of the messages.
func (c *checker) fanOut() *fanOut {
	if c.fan != nil {
		return c.fan
	}
	c.fan = &fanOut{subs: map[string]*subscription{}}
	byKey := map[string]*message{}
	of := func(key string) *message {
		if byKey[key] == nil {
			byKey[key] = &message{key: key}
		}
		return byKey[key]
	}
	for i := range c.ops {
		switch op := &c.ops[i]; op.Kind {
		case KindPublish:
			m := of(op.Logical)
			m.topic, m.metadata = op.Topic, op.Metadata
			m.publishes = append(m.publishes, op)
		case KindSubscribe, KindUnsubscribe:
			c.fan.note(op)
		default:
		}
	}
	c.eachCopy(func(id string, view Task) {
		m := of(view.Message)
		m.copies = append(m.copies, id)
		if m.topic == "" {
			m.topic, _ = subscriptionOf(view.Command)
		}
	})
	for _, key := range sortedKeys(byKey) {
		c.fan.messages = append(c.fan.messages, byKey[key])
	}
	return c.fan
}

// eachCopy calls do for every task of a message that anybody saw, in the order of
// the IDs, with one view of it.
func (c *checker) eachCopy(do func(id string, view Task)) {
	for _, id := range c.taskIDs() {
		if view := c.views[id][0]; view.Message != "" {
			do(id, view)
		}
	}
}

// note takes what a request to create or to delete a subscription says about when
// the subscription was there. A request that the server refused changed nothing.
func (f *fanOut) note(op *Op) {
	if op.Outcome.refused() {
		return
	}
	command := queueOf(op.Topic, op.Subscription)
	sub := f.subs[command]
	if sub == nil {
		sub = &subscription{topic: op.Topic, name: op.Subscription}
		f.subs[command] = sub
	}
	earlier := func(known, t time.Time) time.Time {
		if known.IsZero() || t.Before(known) {
			return t
		}
		return known
	}
	if op.Kind == KindUnsubscribe {
		sub.leaving = earlier(sub.leaving, op.Start)
		return
	}
	sub.filter = op.Filter
	sub.asked = earlier(sub.asked, op.Start)
	if op.Outcome == Ack {
		sub.since = earlier(sub.since, op.End)
	}
}

// acknowledged returns the publishes of the message that were answered with what
// it has become.
func (m *message) acknowledged() []*Op {
	var acked []*Op
	for _, op := range m.publishes {
		if op.Outcome == Ack && op.Published != nil {
			acked = append(acked, op)
		}
	}
	return acked
}

// refused reports whether the server refused every publish of the message, and
// said so that it has written nothing.
func (m *message) refused() bool {
	return len(m.publishes) > 0 && !slices.ContainsFunc(m.publishes, func(op *Op) bool { return !op.Outcome.refused() })
}

// sent returns when the first publish of the message was sent that may have
// stored something of it.
func (m *message) sent() time.Time {
	var first time.Time
	for _, op := range m.publishes {
		if !op.Outcome.refused() && (first.IsZero() || op.Start.Before(first)) {
			first = op.Start
		}
	}
	return first
}

// checkFanOut is I14: a message goes to the subscriptions that its topic has when
// it is published, as one task for each, and a publisher that repeats it changes
// nothing of that (docs/subscriptions.md).
func (c *checker) checkFanOut() {
	fan := c.fanOut()
	for _, m := range fan.messages {
		c.checkPublishAnswers(m)
		c.checkSameAnswer(m, fan)
		c.checkNobodyLeftOut(m, fan)
		c.checkHolders(m, fan)
		c.checkStoredWhole(m)
		c.checkOneMessage(m)
	}
}

// checkPublishAnswers requires an acknowledged publish to name the message it was
// sent for, one task for each subscription with the ID that such a task has, and
// every node to have these tasks.
func (c *checker) checkPublishAnswers(m *message) {
	missing := map[string]bool{}
	for _, op := range m.acknowledged() {
		said := op.Published
		if op.MessageID != "" && said.MessageID != op.MessageID {
			c.fail(i14, "publish-answered-other-message", "", "the publish of message %s that %s sent to %s at %s named it %s, and the answer is about %s",
				m.key, op.Client, op.Node, stamp(op.Start), op.MessageID, said.MessageID)
			continue
		}
		named := map[string]bool{}
		for _, task := range said.Tasks {
			if task.ID != queueOf(said.MessageID, task.Subscription) || named[task.Subscription] {
				c.fail(i14, "publish-answered-other-message", task.ID, "the publish of message %s, which is %s, was answered at %s with this task for the subscription %s",
					m.key, said.MessageID, stamp(op.End), task.Subscription)
			}
			named[task.Subscription] = true
			if lacking := c.nodesWithout(task.ID); len(lacking) > 0 && !missing[task.ID] {
				missing[task.ID] = true
				c.fail(i14, "message-copy-missing", task.ID, "the publish of message %s was acknowledged at %s with this task for the subscription %s, but %s cannot read it",
					m.key, stamp(op.End), task.Subscription, strings.Join(lacking, ", "))
			}
		}
	}
}

// nodesWithout returns the nodes that do not return a task.
func (c *checker) nodesWithout(id string) []string {
	var lacking []string
	for _, n := range c.final.Nodes {
		if _, ok := n.Tasks[id]; !ok {
			lacking = append(lacking, n.Node)
		}
	}
	return lacking
}

// checkSameAnswer requires a publish that was sent after the answer to another one
// of the same message to get that answer again. An answer without tasks binds
// nobody: the message reached no subscription and left nothing, so its ID was free.
func (c *checker) checkSameAnswer(m *message, fan *fanOut) {
	acked := m.acknowledged()
	for _, first := range acked {
		if len(first.Published.Tasks) == 0 {
			continue
		}
		for _, later := range acked {
			if !first.End.Before(later.Start) || slices.Equal(first.Published.Tasks, later.Published.Tasks) {
				continue
			}
			rule := ruleAnswerChanged
			if fan.forgot(m.topic, first.Published.names(), later.Published.names(), later.End) {
				rule = ruleForgotten
			}
			c.fail(i14, rule, "", "message %s was acknowledged at %s for the subscriptions %s, and the publish that was sent at %s was answered with %s",
				m.key, stamp(first.End), listed(first.Published.names()), stamp(later.Start), listed(later.Published.names()))
			return
		}
	}
}

// ruleAnswerChanged names a repeat that got another answer than the first publish.
const ruleAnswerChanged = "publish-answer-changed"

// ruleForgotten names what a server does that looks for the tasks of a message only
// in the queues of the subscriptions that its topic has now, as v0.9.0 did (#1005).
// Such a server does not name the task of a subscription that was deleted since,
// where no task that it does find tells it of that one. When all subscriptions that
// got a message are gone, it takes a repeat for a new message: it answers that nobody
// has it, or gives it to the subscriptions that came later. The tasks of the first
// publish are still there, so docs/subscriptions.md promises the first answer and no
// new recipient. It has a name of its own because it is one defect, which the rules
// beside it would report in three ways.
const ruleForgotten = "repeat-forgot-the-message"

// forgot reports whether a later answer differs from the first one as it does when
// the server has not looked for the tasks of subscriptions that somebody had asked to
// delete by then: it only lacks such subscriptions, or it names others and all of the
// first answer were such.
func (f *fanOut) forgot(topic string, first, later []string, by time.Time) bool {
	if slices.ContainsFunc(later, func(name string) bool { return !slices.Contains(first, name) }) {
		return f.allLeaving(topic, first, by)
	}
	return f.allLeaving(topic, slices.DeleteFunc(slices.Clone(first), func(name string) bool { return slices.Contains(later, name) }), by)
}

// allLeaving reports whether somebody had asked to delete every one of these
// subscriptions of a topic before an instant, so that all of them may have been gone
// by then. No subscription at all is not such a case.
func (f *fanOut) allLeaving(topic string, names []string, before time.Time) bool {
	for _, name := range names {
		sub := f.subs[queueOf(topic, name)]
		if sub == nil || sub.leaving.IsZero() || !sub.leaving.Before(before) {
			return false
		}
	}
	return len(names) > 0
}

// listed writes names for a violation.
func listed(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// checkNobodyLeftOut requires an acknowledged publish to name every subscription
// that certainly was there when the message was published, and whose filter takes
// the message: its creation was acknowledged before the first publish of the
// message was sent, and nobody had asked to delete it when the answer came.
func (c *checker) checkNobodyLeftOut(m *message, fan *fanOut) {
	sent := m.sent()
	reported := map[string]bool{}
	for _, op := range m.acknowledged() {
		named := op.Published.names()
		for _, command := range sortedKeys(fan.subs) {
			sub := fan.subs[command]
			if sub.topic != m.topic || reported[sub.name] || slices.Contains(named, sub.name) || !sub.accepts(m.metadata) || !sub.thereThrough(sent, op.End) {
				continue
			}
			reported[sub.name] = true
			c.fail(i14, "subscription-left-out", "", "the subscription %s of %s was acknowledged at %s, and message %s, first sent at %s, was acknowledged at %s without a task for it",
				sub.name, sub.topic, stamp(sub.since), m.key, stamp(sent), stamp(op.End))
		}
	}
}

// checkHolders requires every subscription that has the message to be one that it
// was for: one that was asked for before the message was stored, whose filter takes
// the message, and which the first answer with tasks names. The first publish
// decides who gets a message, so a repeat gives nothing to a subscription that was
// created since.
func (c *checker) checkHolders(m *message, fan *fanOut) {
	decided, holders, first := c.decidedBy(m), c.holders(m), m.firstAnswer()
	for _, name := range sortedKeys(holders) {
		task, sub := holders[name], fan.subs[queueOf(m.topic, name)]
		switch {
		case sub == nil || sub.asked.IsZero():
			c.fail(i14, "late-subscription-got-message", task, "it is the task of message %s for the subscription %s of %s, which nobody had asked for", m.key, name, m.topic)
		case sub.asked.After(decided):
			c.fail(i14, c.unlessForgotten(m, fan, holders, name, "late-subscription-got-message"), task,
				"it is the task of message %s for the subscription %s, which was first asked for at %s; the message had its recipients by %s",
				m.key, name, stamp(sub.asked), stamp(decided))
		case !sub.accepts(m.metadata):
			c.fail(i14, "message-against-filter", task, "it is the task of message %s for the subscription %s, whose filter %v does not take the metadata %v", m.key, name, sub.filter, m.metadata)
		case first != nil && !slices.Contains(first.Published.names(), name):
			rule := c.unlessForgotten(m, fan, holders, name, "task-outside-the-answer")
			if fan.allLeaving(m.topic, []string{name}, first.End) {
				// The answer came when this subscription may have been gone, and
				// with it what the server knew of its task.
				rule = ruleForgotten
			}
			c.fail(i14, rule, task, "it is the task of message %s for the subscription %s, and the publish that was acknowledged at %s named the tasks for %s",
				m.key, name, stamp(first.End), listed(first.Published.names()))
		}
	}
}

// unlessForgotten returns the rule that a task breaks which a subscription should
// not have: the given one, or ruleForgotten when every subscription that had the
// message before had been asked to be deleted by the time this one got it.
func (c *checker) unlessForgotten(m *message, fan *fanOut, holders map[string]string, late, rule string) string {
	got, known := c.storedAt(holders[late])
	if !known {
		return rule
	}
	var before []string
	for _, name := range sortedKeys(holders) {
		if at, known := c.storedAt(holders[name]); known && at.Before(got) {
			before = append(before, name)
		}
	}
	if fan.allLeaving(m.topic, before, got.Add(c.opt.ClockSlack)) {
		return ruleForgotten
	}
	return rule
}

// storedAt returns when the server stamped a task as created, if anybody saw it.
func (c *checker) storedAt(id string) (time.Time, bool) {
	views := c.views[id]
	if len(views) == 0 {
		return time.Time{}, false
	}
	return views[0].CreatedAt, true
}

// firstAnswer returns the acknowledged publish that named tasks and was answered
// first, or nil. Its answer says who the message was for, once and for all.
func (m *message) firstAnswer() *Op {
	var first *Op
	for _, op := range m.acknowledged() {
		if len(op.Published.Tasks) > 0 && (first == nil || op.End.Before(first.End)) {
			first = op
		}
	}
	return first
}

// holders returns the subscriptions that have the message, each with its task: the
// ones a node or a worker has seen a task of, and the ones that an acknowledged
// publish names.
func (c *checker) holders(m *message) map[string]string {
	holders := map[string]string{}
	for _, id := range m.copies {
		if _, name := subscriptionOf(c.views[id][0].Command); name != "" {
			holders[name] = id
		}
	}
	for _, op := range m.acknowledged() {
		for _, task := range op.Published.Tasks {
			holders[task.Subscription] = task.ID
		}
	}
	return holders
}

// decidedBy returns an instant by which the recipients of the message were decided
// for certain: the first answer that named some, or the moment at which the server
// stamped the first of its tasks. A task that was stored tells every later publish
// who the message was for.
func (c *checker) decidedBy(m *message) time.Time {
	var decided time.Time
	note := func(t time.Time) {
		if decided.IsZero() || t.Before(decided) {
			decided = t
		}
	}
	for _, op := range m.acknowledged() {
		if len(op.Published.Tasks) > 0 {
			note(op.End)
		}
	}
	for _, id := range m.copies {
		for _, view := range c.views[id] {
			note(view.CreatedAt.Add(c.opt.ClockSlack))
		}
	}
	return decided
}

// checkStoredWhole requires the tasks that a message records as stored together to
// be there together. With one shard those are all tasks of the message, and no
// publish is answered publish_incomplete: the messages of the workload are small.
// With several shards the tasks of one shard are stored together, and a publish
// that was acknowledged has stored them all, which checkPublishAnswers looks at.
func (c *checker) checkStoredWhole(m *message) {
	whole := c.opt.Shards <= 1
	if at := slices.IndexFunc(m.publishes, func(op *Op) bool { return op.Error == codePublishIncomplete }); whole && at >= 0 {
		op := m.publishes[at]
		c.fail(i14, "message-stored-in-part", "", "the publish of message %s that was sent to %s at %s was answered %s by a server with one shard, which stores a message for all subscriptions or for none",
			m.key, op.Node, stamp(op.Start), codePublishIncomplete)
		return
	}
	for _, n := range c.final.Nodes {
		for _, id := range m.copies {
			if absent := lackedBeside(n, id, whole); len(absent) > 0 {
				c.fail(i14, "message-stored-in-part", id, "%s has it, a task of message %s for the subscriptions %s, and not the tasks for %s, which were stored with it",
					n.Node, m.key, n.Tasks[id].Recipients, strings.Join(absent, ", "))
				return
			}
		}
	}
}

// lackedBeside returns the subscriptions whose tasks a node lacks although it has
// a task that was stored together with them.
func lackedBeside(n NodeState, id string, whole bool) []string {
	task, ok := n.Tasks[id]
	if !ok {
		return nil
	}
	var absent []string
	for _, name := range storedWith(task, whole) {
		if _, there := n.Tasks[queueOf(task.MessageID, name)]; !there {
			absent = append(absent, name)
		}
	}
	return absent
}

// storedWith returns the subscriptions whose tasks were stored together with a
// task: those of its group, or all recipients where a message is stored as a whole.
func storedWith(task Task, whole bool) []string {
	var with []string
	for group := range strings.SplitSeq(task.Recipients, "|") {
		names := strings.Split(group, ",")
		if whole || slices.Contains(names, task.Subscription) {
			with = append(with, names...)
		}
	}
	return slices.DeleteFunc(with, func(name string) bool { return name == "" })
}

// checkOneMessage requires the tasks of a message to be the tasks of one message:
// all with the same message ID, and each with the ID and in the queue that the task
// for its subscription has. A publish that goes on to another node keeps its ID, and
// an error answer that names no message has stored nothing, so a publisher that
// repeats a message as docs/subscriptions.md says never makes two of it.
func (c *checker) checkOneMessage(m *message) {
	ids := map[string]string{}
	for _, id := range m.copies {
		for _, view := range c.views[id] {
			if _, known := ids[view.MessageID]; !known {
				ids[view.MessageID] = id
			}
			if view.ID != queueOf(view.MessageID, view.Subscription) || view.Command != queueOf(m.topic, view.Subscription) {
				c.fail(i14, "copy-mislabelled", id, "it is in the queue %s and says that it is the task of message %q for the subscription %q", view.Command, view.MessageID, view.Subscription)
				break
			}
		}
	}
	if len(ids) > 1 {
		names := sortedKeys(ids)
		c.fail(i14, "message-published-twice", ids[names[0]], "message %s is stored as %s", m.key, strings.Join(names, " and as "))
		for _, name := range names[1:] {
			c.out[len(c.out)-1].Related = append(c.out[len(c.out)-1].Related, ids[name])
		}
	}
}

// checkRefusedPublishes is the part of I9 that is about messages: a publish that
// the server refused, saying that nothing was written, has made no task, and no
// publish of the workload is refused for what it asks, because the topic is there
// and no other message has its ID.
func (c *checker) checkRefusedPublishes() {
	count, example := 0, ""
	for _, m := range c.fanOut().messages {
		if m.refused() && len(m.copies) > 0 {
			c.fail(i9, "refused-publish-made-a-task", m.copies[0], "the server refused every publish of message %s and said that it wrote nothing", m.key)
		}
		for _, op := range m.publishes {
			if op.Outcome != Rejected || op.Error == featureUnavailable {
				continue
			}
			count++
			if example == "" {
				example = "the publish of message " + m.key + " that " + op.Client + " sent to " + op.Node + " at " + stamp(op.Start) + ": " + op.Error
			}
		}
	}
	if count > 0 {
		c.fail(i9, "valid-publish-refused", "", "%d publishes to a topic that was there, each of a message with an ID of its own, were refused as if they asked for something wrong, for example %s", count, example)
	}
}
