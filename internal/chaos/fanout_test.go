//go:build chaos && unix

package chaos

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The topics that the workload publishes to (docs/subscriptions.md).
const (
	// topicFan always has subscriptions: three that stay for the whole run, and
	// others that come and go.
	topicFan = "chaos-fan"
	// topicFew has only subscriptions that come and go, so a message to it often
	// reaches nobody.
	topicFew = "chaos-few"

	// The subscriptions of topicFan that stay. subscriptionOdd gets the messages
	// whose metadata says that they are odd.
	subscriptionFirst  = "first"
	subscriptionSecond = "second"
	subscriptionOdd    = "odd"

	// parity is the metadata that the filters look at.
	parity     = "parity"
	parityOdd  = "odd"
	parityEven = "even"

	// publishers publish the messages, and consumers are the worker loops that
	// take their tasks. The subscriptions have workers of their own, as they would
	// have anywhere: the other queues keep theirs.
	publishers = 2
	consumers  = 6
	// passingAtOnce bounds how many subscriptions that come and go are there
	// before the client that changes them adds another one. A topic takes sixteen,
	// and each of them is one more task for every message.
	passingAtOnce = 3
	// secondLook is how long after its deletion a subscription is deleted once
	// more when nobody knows what became of a request to create it, and
	// retireWithin how long the nemesis asks to delete its own before it leaves
	// them to the client that changes the subscriptions.
	secondLook   = 6 * time.Second
	retireWithin = 8 * time.Second
	// retiredFor is how long workers still ask for the queue of a subscription
	// after it was deleted: a task that one of them held then can come back.
	retiredFor = 15 * time.Second
	// codeInUse is the answer to the deletion of a subscription whose queue has
	// tasks that wait.
	codeInUse = "subscription_in_use"
)

// staying are the subscriptions of topicFan that stay, each with its filter.
var staying = map[string]map[string]string{
	subscriptionFirst:  nil,
	subscriptionSecond: nil,
	subscriptionOdd:    {parity: parityOdd},
}

// publishSpec describes one message of the workload.
type publishSpec struct {
	// Key is the key of the message, which every publish of it has in its
	// payload.
	Key   string
	Topic string
	// MessageID is the ID that the publisher gives the message. Without one the
	// server chooses it.
	MessageID string
	// Odd is what the filters look at.
	Odd    bool
	Poison bool
}

func (spec publishSpec) metadata() map[string]string {
	if spec.Odd {
		return map[string]string{parity: parityOdd}
	}
	return map[string]string{parity: parityEven}
}

// body is the publish as the server reads it.
func (spec publishSpec) body(r *receiver) map[string]any {
	attempts := maxAttempts
	if spec.Poison {
		attempts = poisonAttempts
	}
	body := map[string]any{"payload": payload{M: spec.Key, Poison: spec.Poison}, "metadata": spec.metadata(), "maxAttempts": attempts}
	if spec.MessageID != "" {
		body["messageId"] = spec.MessageID
	}
	if hook := r.webhook(spec.Key); hook != "" {
		body["webhook"] = hook
	}
	return body
}

// Publish sends one POST /topics/{topic}/publish and records it.
func (a *api) Publish(client, node string, spec publishSpec) Op {
	op := a.begin(Op{Kind: KindPublish, Client: client, Node: node, Logical: spec.Key, Topic: spec.Topic, MessageID: spec.MessageID, Metadata: spec.metadata()})
	ans := a.send(node, http.MethodPost, "/v1/codeq/topics/"+spec.Topic+"/publish", producerToken, spec.body(a.receiver), requestTimeout)
	op.Published = decodePublished(&ans)
	return a.record(op, ans)
}

// decodePublished returns what an answer says of the message: its ID, and with a
// 2xx the tasks that it has become. An acknowledgement that does not say that is
// not one the publisher can use, so it becomes unknown.
func decodePublished(ans *answer) *Published {
	if ans.err != nil {
		return nil
	}
	var said struct {
		MessageID string  `json:"messageId"`
		Tasks     *[]Copy `json:"tasks"`
	}
	err := json.Unmarshal(ans.body, &said)
	acknowledged := ans.outcome() == Ack
	switch {
	case acknowledged && (err != nil || said.MessageID == "" || said.Tasks == nil):
		ans.err = fmt.Errorf("status %d with a body that does not say what the message has become: %.80q", ans.status, ans.body)
		return nil
	case err != nil || said.MessageID == "":
		return nil
	case acknowledged:
		return &Published{MessageID: said.MessageID, Tasks: *said.Tasks}
	}
	return &Published{MessageID: said.MessageID}
}

func TestDecodePublished(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		want    *Published
		outcome Outcome
	}{
		"a message for two":            {202, `{"messageId":"m","tasks":[{"subscription":"a","id":"m:a"},{"subscription":"b","id":"m:b"}]}`, &Published{"m", []Copy{{"a", "m:a"}, {"b", "m:b"}}}, Ack},
		"a message for nobody":         {202, `{"messageId":"m","tasks":[]}`, &Published{MessageID: "m", Tasks: []Copy{}}, Ack},
		"an answer without the tasks":  {202, `{"messageId":"m"}`, nil, Unknown},
		"an answer without the ID":     {202, `{"tasks":[]}`, nil, Unknown},
		"an error that names it":       {503, `{"error":"publish_incomplete","messageId":"m"}`, &Published{MessageID: "m"}, Unknown},
		"an error that names nothing":  {503, `{"error":"leader_unavailable"}`, nil, NotWritten},
		"an error that is no JSON":     {502, `bad gateway`, nil, Unknown},
		"a refusal that names it":      {409, `{"error":"task_id_conflict","messageId":"m"}`, &Published{MessageID: "m"}, Rejected},
		"a leader that is not there":   {503, `{"error":"leader_unavailable","messageId":"m"}`, &Published{MessageID: "m"}, NotWritten},
		"an acknowledgement in pieces": {202, `{"messageId":"m","tasks":[`, nil, Unknown},
	} {
		ans := answer{status: tc.status, body: []byte(tc.body)}
		got := decodePublished(&ans)
		if (got == nil) != (tc.want == nil) || got != nil && (got.MessageID != tc.want.MessageID || !slices.Equal(got.Tasks, tc.want.Tasks)) {
			t.Errorf("%s: read as %+v, want %+v", name, got, tc.want)
		}
		if ans.outcome() != tc.outcome {
			t.Errorf("%s: its outcome is %s, want %s", name, ans.outcome(), tc.outcome)
		}
	}
}

func subscriptionPath(topic, name string) string {
	return "/v1/codeq/admin/topics/" + topic + "/subscriptions/" + name
}

// Subscribe sends one PUT of a subscription and records it. Its queue takes as
// many attempts as any task of the workload.
func (a *api) Subscribe(client, node, topic, name string, filter map[string]string) Op {
	body := map[string]any{"priorityTiers": []int{0}, "maxAttempts": maxAttempts}
	if len(filter) > 0 {
		body["filter"] = map[string]any{"metadata": filter}
	}
	op := a.begin(Op{Kind: KindSubscribe, Client: client, Node: node, Topic: topic, Subscription: name, Filter: filter})
	return a.record(op, a.send(node, http.MethodPut, subscriptionPath(topic, name), producerToken, body, requestTimeout))
}

// Unsubscribe sends one DELETE of a subscription and records it. It does not ask
// to purge the queue, so the server refuses while tasks wait there, and every task
// of an acknowledged message is still there at the end.
func (a *api) Unsubscribe(client, node, topic, name string) Op {
	op := a.begin(Op{Kind: KindUnsubscribe, Client: client, Node: node, Topic: topic, Subscription: name})
	return a.record(op, a.send(node, http.MethodDelete, subscriptionPath(topic, name)+"?deletionPolicy=Delete", producerToken, nil, requestTimeout))
}

// CreateTopics creates the topics of the workload and the subscriptions that stay,
// through whichever node accepts the writes. The requests for the subscriptions go
// into the history: the checker has to know since when each is there.
func (a *api) CreateTopics(fan *fanned, timeout time.Duration) error {
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": maxAttempts}
	for _, topic := range []string{topicFan, topicFew} {
		if err := a.untilAccepted(timeout, http.MethodPut, "/v1/codeq/admin/topics/"+topic, policy); err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(staying) {
		fan.add(topicFan, name)
		for deadline, n := time.Now().Add(timeout), 0; ; n++ {
			op := a.Subscribe("operator", a.cluster.ids[n%len(a.cluster.ids)], topicFan, name, staying[name])
			if op.Outcome == Ack {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("could not create the subscription %s of %s within %s: status %d: %s", name, topicFan, timeout, op.Status, op.Error)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return nil
}

// passing reports whether a queue is the one of a subscription that comes and goes.
func passing(command string) bool {
	topic, name := subscriptionOf(command)
	if _, stays := staying[name]; stays && topic == topicFan {
		return false
	}
	return name != ""
}

// subscribed is a subscription that somebody has asked for.
type subscribed struct {
	topic, name string
	// unwanted says that nobody needs it any more, and gone when its deletion was
	// acknowledged.
	unwanted bool
	gone     time.Time
	// doubted says that nobody knows what became of a request to create it. Such a
	// request can arrive after the deletion, and then the subscription is there
	// again. swept says that it was deleted once more for that reason.
	doubted, swept bool
}

func (sub *subscribed) command() string { return queueOf(sub.topic, sub.name) }

// fanned is what the clients of a run share about the topics: the subscriptions
// that somebody has asked for, and the messages that still lack an answer.
type fanned struct {
	// on says that the topics are there and somebody publishes to them, and
	// reached that a message to topicFan was acknowledged with tasks.
	on, reached atomic.Bool

	mu   sync.Mutex
	subs []*subscribed
	// open are the messages that have a name and that no answer has settled.
	open []publishSpec
}

// add notes a subscription before the first request for it is sent, so that
// workers ask for its queue whatever becomes of the request.
func (f *fanned) add(topic, name string) *subscribed {
	f.mu.Lock()
	defer f.mu.Unlock()
	sub := &subscribed{topic: topic, name: name}
	f.subs = append(f.subs, sub)
	return sub
}

// change applies a change to a subscription under the lock.
func (f *fanned) change(sub *subscribed, change func(sub *subscribed)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(sub)
}

// which returns the subscriptions that keep is true for.
func (f *fanned) which(keep func(sub subscribed) bool) []*subscribed {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*subscribed
	for _, sub := range f.subs {
		if keep(*sub) {
			out = append(out, sub)
		}
	}
	return out
}

// here returns how many subscriptions that come and go may be there now.
func (f *fanned) here() int {
	return len(f.which(func(sub subscribed) bool { return passing(sub.command()) && sub.gone.IsZero() }))
}

// unwanted reports whether a queue is the one of a subscription that is to be
// deleted.
func (f *fanned) unwanted(command string) bool {
	if _, name := subscriptionOf(command); name == "" {
		return false
	}
	return len(f.which(func(sub subscribed) bool { return sub.unwanted && sub.command() == command })) > 0
}

// queues returns the commands of the queues of the subscriptions: all of them, or
// those in which a task can wait now. A subscription that was deleted has no
// waiting task, and what its workers held has come back after a while. One that
// may be there again is asked for until it was deleted once more.
func (f *fanned) queues(all bool) []string {
	subs := f.which(func(sub subscribed) bool {
		return all || sub.gone.IsZero() || time.Since(sub.gone) < retiredFor || sub.doubted && !sub.swept
	})
	commands := make([]string, len(subs))
	for i, sub := range subs {
		commands[i] = sub.command()
	}
	return commands
}

// leave notes a message that has a name and no answer, to be sent again later.
func (f *fanned) leave(spec publishSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open = append(f.open, spec)
}

// takeOpen returns the messages that were left, each once.
func (f *fanned) takeOpen() []publishSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	open := slices.DeleteFunc(f.open, func(spec publishSpec) bool {
		again := seen[spec.Key]
		seen[spec.Key] = true
		return again
	})
	f.open = nil
	return open
}

// startFanOut starts the publishers, the workers of the subscriptions and the
// client that changes the subscriptions, once the topics are there.
func (w *workload) startFanOut() {
	w.fan.on.Store(true)
	for p := range publishers {
		w.producing.Add(1)
		go w.publishMessages(p, w.client())
	}
	for c := range consumers {
		w.working.Add(1)
		go w.work(c%workerCount, slotsPerWorker+c/workerCount, w.client(), func() []string { return w.fan.queues(w.calm.Load()) })
	}
	w.producing.Add(1)
	go w.changeSubscriptions(w.client())
}

// pausable returns the queues that the operator pauses: the busiest one most
// often, and the queue of a subscription once there is one.
func (w *workload) pausable() []string {
	return slices.Concat(pausedCommands, w.pausedSubscriptions())
}

// pausedSubscriptions returns the queues of the subscriptions that the operator
// pauses.
func (w *workload) pausedSubscriptions() []string {
	if !w.fan.on.Load() {
		return nil
	}
	return []string{queueOf(topicFan, subscriptionSecond)}
}

// publishMessages publishes messages until told to stop. Most of them go to the
// topic that always has subscriptions, and most have an ID of the publisher's. The
// first one goes there in any case: the client that changes the subscriptions
// waits for it.
func (w *workload) publishMessages(p int, api *api) {
	defer w.producing.Done()
	client := fmt.Sprintf("publisher-%d", p+1)
	rng := stream(w.seed, client)
	pick := newPicker(rng, w.nodes)
	for n := 0; !stopped(w.stopProducing); n++ {
		spec := publishSpec{Key: fmt.Sprintf("f%d-%06d", p+1, n), Topic: topicFan, Odd: rng.IntN(2) == 0, Poison: rng.IntN(33) == 0}
		if rng.IntN(4) == 0 && n > 0 {
			spec.Topic = topicFew
		}
		if rng.IntN(5) != 0 {
			spec.MessageID = "m-" + spec.Key
		}
		w.publish(api, client, pick, rng, spec)
		// About two messages in a second, both publishers together: every task
		// is read from every node at the end, which takes a long run minutes.
		if !pause(w.stopProducing, between(rng, 600*time.Millisecond, 1400*time.Millisecond)) {
			return
		}
	}
}

// publish sends a message as docs/subscriptions.md tells a publisher to: again,
// each time to another node, until the server has answered it or the publisher
// loses patience, and under the ID that an answer gave it if it had none. One in
// four is sent once more after it was acknowledged.
//
// A message that has a name and still no answer is left for later: when the faults
// are over somebody sends it again. Only a message that the server was to name, and
// whose publish got no answer at all, is given up, because a repeat would be another
// message. An error answer that names no message has stored nothing, so such a
// publish is sent again as it is.
func (w *workload) publish(api *api, client string, pick *picker, rng *rand.Rand, spec publishSpec) {
	var op Op
	for started := time.Now(); ; {
		op = api.Publish(client, pick.node(), spec)
		if spec.MessageID == "" && op.Published != nil {
			spec.MessageID = op.Published.MessageID
		}
		if !op.Outcome.Again() {
			break
		}
		if spec.MessageID == "" && op.Status < http.StatusBadRequest {
			return
		}
		pick.move()
		if !pause(w.stopProducing, between(rng, 20*time.Millisecond, 100*time.Millisecond)) || time.Since(started) >= patience {
			break
		}
	}
	switch {
	case op.Outcome == Ack:
		if spec.Topic == topicFan && len(op.Published.Tasks) > 0 {
			w.fan.reached.Store(true)
		}
		w.maybeOnceMore(pick, rng, func(node string) Op { return api.Publish(client, node, spec) })
	case op.Outcome == Unknown && spec.MessageID != "":
		w.fan.leave(spec)
	}
}

// changeSubscriptions adds a subscription to one of the topics, leaves it there for
// some seconds and deletes it, until told to stop. Every one has a name of its own,
// so the checker knows that a subscription was not there before somebody asked for
// it. One in three takes only the messages that are even. The first one comes when
// a message has reached the subscriptions that stay, so that even the shortest run
// has a subscription that is later than a message.
func (w *workload) changeSubscriptions(api *api) {
	defer w.producing.Done()
	const client = "subscriber"
	rng := stream(w.seed, client)
	pick := newPicker(rng, w.nodes)
	for !w.fan.reached.Load() {
		if !pause(w.stopProducing, 50*time.Millisecond) {
			return
		}
	}
	for n := 0; !stopped(w.stopProducing); n++ {
		w.tidySubscriptions(api, client, pick, rng)
		if w.fan.here() < passingAtOnce {
			topic, filter := topicFan, map[string]string(nil)
			if n%2 == 1 {
				topic = topicFew
			}
			if n%3 == 2 {
				filter = map[string]string{parity: parityEven}
			}
			sub := w.subscribe(api, client, pick, rng, topic, fmt.Sprintf("passing-%03d", n), filter)
			if !pause(w.stopProducing, between(rng, 1500*time.Millisecond, 4*time.Second)) {
				return
			}
			w.fan.change(sub, func(sub *subscribed) { sub.unwanted = true })
			w.unsubscribe(api, client, pick, rng, sub, 3*time.Second)
		}
		if !pause(w.stopProducing, between(rng, 500*time.Millisecond, 2*time.Second)) {
			return
		}
	}
}

// subscribe asks for a subscription until the server answers. Workers ask for its
// queue from before the first request.
func (w *workload) subscribe(api *api, client string, pick *picker, rng *rand.Rand, topic, name string, filter map[string]string) *subscribed {
	sub := w.fan.add(topic, name)
	insist(pick, rng, func(node string) Op {
		op := api.Subscribe(client, node, topic, name, filter)
		if op.Outcome == Unknown {
			w.fan.change(sub, func(sub *subscribed) { sub.doubted = true })
		}
		return op
	})
	return sub
}

// unsubscribe asks to delete a subscription until that is acknowledged, and reports
// whether it was in the given time. The server keeps a subscription while tasks wait
// in its queue, so the request is sent again once the workers have taken them.
func (w *workload) unsubscribe(api *api, client string, pick *picker, rng *rand.Rand, sub *subscribed, within time.Duration) bool {
	for started := time.Now(); time.Since(started) < within && !stopped(w.stopProducing); {
		op := api.Unsubscribe(client, pick.node(), sub.topic, sub.name)
		switch {
		case op.Outcome == Ack:
			w.fan.change(sub, func(sub *subscribed) {
				if sub.gone.IsZero() {
					sub.gone = time.Now()
				} else if time.Since(sub.gone) > secondLook {
					sub.swept = true
				}
			})
			return true
		case op.Outcome.Again():
			pick.move()
		case op.Error != codeInUse:
			return false // the cluster does not offer it
		}
		time.Sleep(between(rng, 100*time.Millisecond, 300*time.Millisecond))
	}
	return false
}

// tidySubscriptions deletes the subscriptions that nobody needs any more and that
// are still there: those whose deletion did not get through. One whose creation
// nobody answered is deleted a second time some seconds later, because the request
// for it may have arrived since.
func (w *workload) tidySubscriptions(api *api, client string, pick *picker, rng *rand.Rand) {
	for _, sub := range w.fan.which(func(sub subscribed) bool {
		return sub.unwanted && (sub.gone.IsZero() || sub.doubted && !sub.swept && time.Since(sub.gone) > secondLook)
	}) {
		w.unsubscribe(api, client, pick, rng, sub, time.Second)
	}
}

// fanOut creates the topics with their subscriptions and starts the clients that
// publish to them and change the subscriptions. From then on the checker holds the
// cluster to what docs/subscriptions.md says.
func (s *scenario) fanOut() error {
	if err := s.api.CreateTopics(s.work.fan, startTimeout); err != nil {
		return err
	}
	s.fanout = true
	s.work.startFanOut()
	return nil
}

// queues returns the commands of all queues that the run has put tasks into.
func (s *scenario) queues() []string {
	return append(slices.Clone(workloadCommands), s.work.fan.queues(true)...)
}

// completeMessages sends every message again that has a name and no answer, now
// that the faults are over, until the server has answered it. A publish that was
// answered publish_incomplete, or not at all, ends with a task for each subscription
// when it is repeated, and the checker looks whether it did.
func (s *scenario) completeMessages() {
	open := s.work.fan.takeOpen()
	pick := newPicker(s.rng, s.work.nodes)
	for _, spec := range open {
		var last Op
		if !insist(pick, s.rng, func(node string) Op {
			last = s.api.Publish("publisher-again", node, spec)
			return last
		}) {
			s.problem("message %s had no answer while faults were injected, and of %d such messages it was not acknowledged within %s when it was sent again after the heal: status %d: %s",
				spec.Key, len(open), *flagRecovery, last.Status, last.Error)
			return
		}
	}
	s.t.Logf("%d messages that had no answer while faults were injected were sent again after the heal, and acknowledged", len(open))
}

// A cluster with one shard stores a message in one write, and its leader is taken
// away in every way the harness has while messages are published: cut off, killed,
// stopped by SIGSTOP and stopped in order. Each time a subscription is created while
// the leader is away, and the node that is cut off or stands still is asked for
// messages and for a subscription of its own. It must not answer from what it knew.
func TestChaos_FanOut(t *testing.T) {
	runScenario(t, publishThroughFaults)
}

// The same with three shards. The tasks of a message go to the shards that own
// their IDs, in one write for each, and a publish needs one node that leads the
// first shard and all those that get a task. After a fault the shards elect their
// leaders one by one, often on different nodes, and a publish that arrives then has
// to be refused as a whole or to leave something that a repeat completes.
func TestChaos_FanOutShards(t *testing.T) {
	runPlan(t, plan{cluster: clusterSpec{shards: 3}, schedules: scheduleCommands, ordered: true, fanout: true, nemesis: publishThroughFaults})
}

// leaderAway takes the node that leads away from the two others for a time.
type leaderAway struct {
	name, undo string
	do, end    func(c *Cluster, node string) error
	// listens says that the node takes requests while it is away: it is cut off
	// or stands still, and its clients do not know.
	listens   bool
	low, high time.Duration
}

var leaderAways = []leaderAway{
	{
		name: "partition", undo: "heal", listens: true, low: time.Second, high: 2500 * time.Millisecond,
		do:  func(c *Cluster, node string) error { c.Partition([]string{node}, c.Others(node)); return nil },
		end: func(c *Cluster, _ string) error { c.Heal(); return nil },
	},
	{name: "kill", undo: "restart", do: (*Cluster).Kill, end: (*Cluster).Restart, low: 500 * time.Millisecond, high: 1500 * time.Millisecond},
	{
		name: "pause", undo: "resume", listens: true, low: 5 * raftElectionMS * time.Millisecond, high: 10 * raftElectionMS * time.Millisecond,
		do: (*Cluster).Pause, end: (*Cluster).Resume,
	},
	{name: "stop", undo: "restart", do: (*Cluster).Stop, end: (*Cluster).Restart, low: 500 * time.Millisecond, high: 1500 * time.Millisecond},
}

// apartRounds is how many rounds a scenario with several shards adds at most when
// no fault has left the leaders of its shards on different nodes yet.
const apartRounds = 6

// publishThroughFaults takes the leader away, one way after the other, while
// messages are published and subscriptions change. The first round cuts the cluster
// in two. Which of the other faults comes next depends on the seed, so that a short
// run with several shards, which has time for two or three rounds, does not always
// see the same ones.
func publishThroughFaults(s *scenario) {
	if !s.pauseUnderOneLeader() {
		return
	}
	late := 0
	for round := 0; ; round++ {
		if !s.running() {
			// Several shards have to be seen with their leaders apart once.
			if s.cluster.shards <= 1 || s.apart > 0 || late == apartRounds || len(s.problems) > 0 || s.stalled {
				break
			}
			late++
		}
		leader := s.leader()
		if leader == "" {
			return
		}
		s.betweenRounds()
		away := leaderAways[0]
		if at := round % len(leaderAways); at > 0 {
			away = leaderAways[1+(at-1+int(s.seed%3))%3]
		}
		if !s.publishWhileAway(away, leader) {
			return
		}
		s.dwell(500*time.Millisecond, 1500*time.Millisecond)
	}
	if s.cluster.shards > 1 && s.apart == 0 && len(s.problems) == 0 && !s.stalled {
		s.problem(unfair+"in %d rounds no publish arrived while the shards had their leaders on different nodes", late)
	}
	if s.leader() != "" {
		s.betweenRounds()
	}
}

// betweenRounds ends the last round, now that one node leads everything again.
// Every message of the round is sent once more, as a publisher sends again what it
// has no answer to, and as some send again what they have one for: each of them gets
// an answer now, and it has to be the first one. Then the subscriptions of the round
// are deleted. A topic takes sixteen, and every one that stays is one more task for
// each message, so they must not pile up. What is not deleted in time is left to the
// client that changes the subscriptions.
//
// When they are gone the messages are sent a third time. Their tasks are still
// there, so the answer is the first one once more, with the task of a subscription
// that is deleted, and nobody who has come since gets the message (#1005).
func (s *scenario) betweenRounds() {
	pick := newPicker(s.rng, s.work.nodes)
	again := func() {
		for _, spec := range s.again {
			s.work.publish(s.api, "nemesis", pick, s.rng, spec)
		}
	}
	again()
	gone := len(s.passed) > 0
	for _, sub := range s.passed {
		s.work.fan.change(sub, func(sub *subscribed) { sub.unwanted = true })
		if !s.work.unsubscribe(s.api, "nemesis", pick, s.rng, sub, retireWithin) {
			s.t.Logf("%s was not deleted within %s; tasks kept waiting in its queue, or no node took the request", sub.command(), retireWithin)
			gone = false
		}
	}
	if gone {
		again()
	}
	s.again, s.passed = nil, nil
}

// publishWhileAway takes the leader away, has a subscription created by the nodes
// that are left, and sends messages to every node that listens, the one that is away
// among them. That one is asked for a subscription too. Then the leader comes back.
// The messages are sent again before the next round, and the subscriptions deleted.
func (s *scenario) publishWhileAway(away leaderAway, leader string) bool {
	// What a round creates is named after the number of its first fault.
	round, rest := s.faults, s.cluster.Others(leader)
	if !s.inject(away.name, leader, true, func() error { return away.do(s.cluster, leader) }) || !s.settle(away.name+" "+leader) {
		return false
	}
	s.again = append(s.again, s.publishWhileApart(round, rest)...)

	// The two that are left have a majority, so the subscription has to come.
	during := s.work.fan.add(topicFan, fmt.Sprintf("during-%03d", round))
	if !s.inject("subscribe", during.command(), true, func() error {
		var last Op
		if !insist(newPicker(s.rng, rest), s.rng, func(node string) Op {
			last = s.api.Subscribe("nemesis", node, during.topic, during.name, nil)
			if last.Outcome == Unknown {
				s.work.fan.change(during, func(sub *subscribed) { sub.doubted = true })
			}
			return last
		}) {
			return fmt.Errorf("the nodes that are left did not create it within %s: status %d: %s", *flagRecovery, last.Status, last.Error)
		}
		return nil
	}) {
		return false
	}

	// Clients that do not know of the fault go on asking every node. The messages
	// are sent after the subscription was acknowledged, so it has to get them all,
	// also from a node that has not heard of it.
	nodes := rest
	var behind *subscribed
	var asked <-chan Op
	if away.listens {
		nodes = s.cluster.ids
		behind = s.work.fan.add(topicFew, fmt.Sprintf("behind-%03d", round))
		s.work.fan.change(behind, func(sub *subscribed) { sub.doubted = true })
		asked = s.meanwhile(func(a *api) Op { return a.Subscribe("nemesis", leader, behind.topic, behind.name, nil) })
	}
	var answers []<-chan Op
	for i, node := range nodes {
		spec := publishSpec{Key: fmt.Sprintf("away-%03d-%s", round, node), Topic: topicFan, Odd: i%2 == 0}
		if node == leader && i%2 == 1 {
			spec.Topic = topicFew
		}
		spec.MessageID = "m-" + spec.Key
		s.again = append(s.again, spec)
		answers = append(answers, s.meanwhile(func(a *api) Op { return a.Publish("nemesis", node, spec) }))
	}
	s.dwell(away.low, away.high)
	if !s.inject(away.undo, leader, true, func() error { return away.end(s.cluster, leader) }) || !s.settle(away.undo+" "+leader) {
		return false
	}
	told := map[Outcome]int{}
	for _, answer := range answers {
		told[(<-answer).Outcome]++
	}
	if asked != nil {
		s.t.Logf("%s was asked for the subscription %s while it was away: %s", leader, behind.command(), describe(<-asked))
	}
	s.t.Logf("%d messages were sent while %s was away, after %s was there: %d acknowledged, %d refused, %d not written, %d without an answer",
		len(answers), leader, during.command(), told[Ack], told[Rejected], told[NotWritten], told[Unknown])
	if s.passed = append(s.passed, during); behind != nil {
		s.passed = append(s.passed, behind)
	}
	return true
}

// describe says how a request ended.
func describe(op Op) string {
	if op.Outcome == Ack {
		return fmt.Sprintf("acknowledged with %d after %s", op.Status, op.End.Sub(op.Start).Round(time.Millisecond))
	}
	return fmt.Sprintf("%s (%d %s) after %s", op.Outcome, op.Status, op.Error, op.End.Sub(op.Start).Round(time.Millisecond))
}

// meanwhile sends one request with a client of its own and returns where its record
// arrives. The request ends within its timeout, whatever becomes of the node.
func (s *scenario) meanwhile(send func(a *api) Op) <-chan Op {
	done := make(chan Op, 1)
	client := s.api.session()
	go func() {
		defer client.close()
		done <- send(client)
	}()
	return done
}

// publishWhileApart sends messages to the nodes that are left if the shards have
// their leaders on different nodes now, which is how a fault leaves them more often
// than not. A message with an ID of the publisher's may have been published before,
// and a task of it can be on any shard, so it needs one node that leads them all. One
// that the server names needs the first shard and those that get a task of it. Until
// a node has what a publish needs, the publish is refused and nothing is stored
// (docs/subscriptions.md, "Several shards"), or it is answered publish_incomplete and
// a repeat completes it. Each node gets a message of either kind. It returns the
// messages that somebody can send again.
func (s *scenario) publishWhileApart(round int, nodes []string) []publishSpec {
	if s.cluster.shards <= 1 {
		return nil
	}
	led := s.leadersApart(2 * time.Second)
	if led == nil {
		return nil
	}
	var specs []publishSpec
	var answers []<-chan Op
	for i, node := range slices.Concat(nodes, nodes) {
		spec := publishSpec{Key: fmt.Sprintf("apart-%03d-%d", round, i), Topic: topicFan, Odd: i%2 == 0}
		if i < len(nodes) {
			spec.MessageID = "m-" + spec.Key
		}
		specs = append(specs, spec)
		answers = append(answers, s.meanwhile(func(a *api) Op { return a.Publish("nemesis", node, spec) }))
	}
	// The requests are with the nodes at once, and a node waits up to two seconds
	// for a leader before it answers. What counts is how the shards were led when
	// the requests came.
	still := s.leadersApart(0)
	told := map[string]int{}
	for i, answer := range answers {
		op := <-answer
		told[string(op.Outcome)+" "+op.Error]++
		if specs[i].MessageID == "" && op.Published != nil {
			specs[i].MessageID = op.Published.MessageID
		}
	}
	// A message that the server was to name, and whose publish no answer has named,
	// cannot be sent again: a repeat would be another message.
	sent := len(specs)
	specs = slices.DeleteFunc(specs, func(spec publishSpec) bool { return spec.MessageID == "" })
	if still == nil {
		s.t.Logf("the shards had their leaders on different nodes (%v), and no longer when %d messages had been sent; they count for nothing", led, sent)
		return specs
	}
	s.apart += sent
	var how []string
	for _, answer := range sortedKeys(told) {
		how = append(how, fmt.Sprintf("%d %s", told[answer], strings.TrimSpace(answer)))
	}
	s.t.Logf("%d messages arrived while the shards had their leaders on different nodes (%v): %s", sent, led, strings.Join(how, ", "))
	return specs
}

// leadersApart returns how many shards each node leads once every shard has a
// leader, if they are not all on one node, and nil if they are or if some shard has
// no leader within the given time.
func (s *scenario) leadersApart(within time.Duration) map[string]int {
	for deadline := time.Now().Add(within); ; time.Sleep(50 * time.Millisecond) {
		led, shards := s.cluster.ledShards()
		if shards == s.cluster.shards {
			if len(led) > 1 {
				return led
			}
			return nil
		}
		if !time.Now().Before(deadline) {
			return nil
		}
	}
}

// checkLostCopyIsDetected takes a task of an acknowledged message from every node,
// and requires the checker to notice. A run without such a message has not tested
// I14, which only a cluster that does not publish to the end may cause.
func (s *scenario) checkLostCopyIsDetected(ops []Op, final FinalState, opt Options) {
	for i := range ops {
		op := &ops[i]
		if op.Kind != KindPublish || op.Outcome != Ack || op.Published == nil || len(op.Published.Tasks) == 0 {
			continue
		}
		victim := op.Published.Tasks[0].ID
		lost := copyState(final)
		for n := range lost.Nodes {
			delete(lost.Nodes[n].Tasks, victim)
			delete(lost.Nodes[n].Results, victim)
		}
		if !hasRule(Check(ops, lost, opt), "message-copy-missing", victim) {
			s.t.Errorf("the checker did not notice that %s, a task of an acknowledged message, was removed from every node", victim)
		}
		return
	}
	if refuses(ops, KindPublish) {
		s.t.Logf("the cluster publishes no message; the run says nothing about I14")
	} else {
		s.t.Errorf("no message was acknowledged with a task; the publishers did nothing")
	}
}

// checkLateCopyIsDetected gives a message to a subscription that was asked for
// after the message had been acknowledged, as a server would that asks who is
// subscribed now when a publish is repeated, and requires the checker to notice.
func (s *scenario) checkLateCopyIsDetected(ops []Op, final FinalState, opt Options) {
	c := newChecker(ops, final, opt)
	fan := c.fanOut()
	for _, m := range fan.messages {
		first := m.firstAnswer()
		if first == nil {
			continue
		}
		stored, ok := final.view(first.Published.Tasks[0].ID)
		if !ok {
			continue
		}
		for _, command := range sortedKeys(fan.subs) {
			sub := fan.subs[command]
			if sub.topic != m.topic || !sub.asked.After(first.End) || !sub.accepts(m.metadata) {
				continue
			}
			stored.ID, stored.Command, stored.Subscription = queueOf(stored.MessageID, sub.name), command, sub.name
			forged := copyState(final)
			for n := range forged.Nodes {
				forged.Nodes[n].Tasks[stored.ID] = stored
			}
			if !hasRule(Check(ops, forged, opt), "late-subscription-got-message", stored.ID) {
				s.t.Errorf("the checker did not notice that message %s, acknowledged at %s, has a task for the subscription %s, which was asked for at %s",
					m.key, stamp(first.End), sub.name, stamp(sub.asked))
			}
			return
		}
	}
	if refuses(ops, KindPublish) {
		return
	}
	s.t.Errorf("no subscription was asked for after a message of its topic was acknowledged; the subscriber did nothing")
}
