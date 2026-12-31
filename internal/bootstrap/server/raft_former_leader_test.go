package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/internal/chaos"
	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A leader that stood still (#884): a cluster of three in which node-1 leads
// with a lease that does not end, as on a machine whose clock does not move,
// and is then cut off. The others elect another leader and go on; node-1
// still takes itself for the leader, as a process does in the first instants
// after it was stopped and continued. Whatever it would answer from its store
// without a commit, it must not answer.

const (
	formerNode     = 0 // node-1
	formerQueue    = "FORMER_QUEUE"
	formerDedup    = "the-same-order"
	formerKey      = "the-same-request"
	formerName     = "the-named-task"
	formerTopic    = "former-topic"
	formerSilent   = "former-silent" // a topic without subscriptions
	formerMessage  = "the-published-message"
	formerSchedule = "former-schedule"
)

// formerCluster is the cluster, with the Raft links of node-1.
type formerCluster struct {
	*fwdCluster
	links    []*chaos.Proxy
	workers  [3]string
	producer [3]string
}

func startFormerCluster(t *testing.T) *formerCluster {
	t.Helper()
	raftPorts := pickThreeFreePorts(t)
	streamPorts, err := ports.Free(6)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{topicNodeOne, topicNodeTwo, topicNodeThree}
	c := &formerCluster{fwdCluster: &fwdCluster{t: t, nodes: make([]*fwdNode, len(ids))}}
	raftPeers, httpPeers := map[string]string{}, map[string]string{}
	for i, id := range ids {
		raftPeers[id] = "127.0.0.1:" + raftPorts[i]
		n := &fwdNode{id: id}
		n.server = httptest.NewServer(n)
		httpPeers[id] = n.server.URL
		c.nodes[i] = n
		c.workers[i] = "127.0.0.1:" + strconv.Itoa(streamPorts[2*i])
		c.producer[i] = "127.0.0.1:" + strconv.Itoa(streamPorts[2*i+1])
	}
	// Every voter reaches each of the others through a proxy of its own.
	dial := map[string]map[string]string{}
	for i, from := range ids {
		dial[from] = map[string]string{}
		for j, to := range ids {
			if i == j {
				continue
			}
			link, err := chaos.NewProxy(raftPeers[to])
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = link.Close() })
			dial[from][to] = link.Addr()
			if i == formerNode || j == formerNode {
				c.links = append(c.links, link)
			}
		}
	}
	// node-2 forms the group: node-1 would wait a minute before it asked for a
	// vote.
	for _, i := range []int{0, 2, 1} {
		cfg := staticForwardConfig(t)
		tellsReceivers(100)(cfg)
		pcfg, _ := json.Marshal(map[string]any{topicPersistencePathKey: t.TempDir() + "/pebble", fwdNumShards: 1})
		cfg.PersistenceProvider, cfg.PersistenceConfig = topicTestStorageProvider, pcfg
		cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = c.workers[i], c.producer[i]
		cfg.Raft = config.RaftConfig{
			Enabled: true, SelfID: ids[i], BindAddr: raftPeers[ids[i]], Bootstrap: i == 1, Peers: raftPeers,
			PeerHTTPAddrs: httpPeers, PeerDialAddrs: dial[ids[i]],
			MuxEnabled: true, CommitMS: 10, ApplyTimeoutSeconds: 3,
		}
		steadyTimeouts(&cfg.Raft)
		if i == formerNode {
			cfg.Raft.HeartbeatMS, cfg.Raft.ElectionMS, cfg.Raft.LeaderLeaseMS = 60_000, 60_000, 60_000
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("[%s] validate: %v", ids[i], err)
		}
		app, err := NewApplication(cfg)
		if err != nil {
			t.Fatalf("[%s] app: %v", ids[i], err)
		}
		SetupMappings(app)
		c.nodes[i].app = app
		c.nodes[i].handler.Store(openapi.Check(t, app.Engine))
		node := c.nodes[i]
		t.Cleanup(node.stop)
	}
	return c
}

func (c *formerCluster) group(node int) *raftpkg.DB {
	c.t.Helper()
	group, ok := c.nodes[node].app.RaftGroups[0].(*raftpkg.DB)
	if !ok {
		c.t.Fatalf("the group of %s is a %T", c.nodes[node].id, c.nodes[node].app.RaftGroups[0])
	}
	return group
}

// makeFormerLead hands the leadership to node-1 and waits until the cluster
// can do everything this test asks of it.
func (c *formerCluster) makeFormerLead() {
	c.t.Helper()
	wait.Until(c.t, 30*time.Second, "node-1 to lead", func() bool {
		leader := c.waitLeaderOfAll(20 * time.Second)
		if leader == formerNode {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.group(leader).TransferLeadership(ctx, c.nodes[formerNode].id)
		return false
	})
	c.waitFormed()
}

// cutOff takes node-1 off the network of the voters and returns the node the
// others elect. Nothing reaches node-1 and nothing it sends arrives.
func (c *formerCluster) cutOff() (heir int) {
	c.t.Helper()
	for _, link := range c.links {
		link.Block(chaos.Up)
		link.Block(chaos.Down)
	}
	wait.Until(c.t, 20*time.Second, "the others to elect a leader", func() bool {
		for _, node := range []int{1, 2} {
			other := 3 - node
			if c.group(node).IsLeader() && c.group(other).LeaderHTTPAddr() == c.nodes[node].server.URL {
				heir = node
				return true
			}
		}
		return false
	})
	return heir
}

// auditTrail returns the records a node has of what administrators did.
func (c *formerCluster) auditTrail(node int) []any {
	c.t.Helper()
	r := c.call(node, http.MethodGet, pathAudit+"?limit=500", fwdToken, nil, nil)
	c.expect(r, http.StatusOK, "", "the audit trail of "+c.nodes[node].id)
	records, _ := r.body["records"].([]any)
	return records
}

func (c *formerCluster) heal() {
	for _, link := range c.links {
		link.Heal()
	}
}

func (c *formerCluster) mustLead(when string) {
	c.t.Helper()
	if !c.group(formerNode).IsLeader() {
		c.t.Fatalf("node-1 no longer takes itself for the leader %s, so this test shows nothing", when)
	}
}

// task creates a task through a node and returns its ID.
func (c *formerCluster) task(node int, command string, more map[string]any) string {
	c.t.Helper()
	body := map[string]any{keyCommand: command, keyPayload: map[string]any{"k": "v"}}
	for key, value := range more {
		body[key] = value
	}
	r := c.call(node, http.MethodPost, pathTasks, fwdToken, body, nil)
	c.expect(r, http.StatusAccepted, "", "create "+command+" on "+c.nodes[node].id)
	id, _ := r.body[keyID].(string)
	return id
}

// take claims the task of a command through a node.
func (c *formerCluster) take(node int, command, want string) {
	c.t.Helper()
	r := c.call(node, http.MethodPost, pathClaim, fwdToken, map[string]any{keyCommands: []string{command}, fwdLease: 120}, nil)
	c.expect(r, http.StatusOK, "", "claim "+command+" on "+c.nodes[node].id)
	if r.body[keyID] != want {
		c.t.Fatalf("claimed %v of %s, want %s", r.body[keyID], command, want)
	}
}

func (c *formerCluster) finish(node int, id string) {
	c.t.Helper()
	r := c.call(node, http.MethodPost, pathTasks+"/"+id+"/result", fwdToken, map[string]any{"status": "COMPLETED", "result": map[string]any{"ok": true}}, nil)
	c.expect(r, http.StatusOK, "", "finish "+id+" on "+c.nodes[node].id)
}

// probe is one request to node-1 whose answer its store would give without a
// commit.
type probe struct {
	name   string
	method string
	path   string
	body   any
	// old is the status its store stands for, which is what a node answers
	// that asks nobody.
	old int
}

// formerWorld is what the cluster holds when node-1 is asked.
type formerWorld struct {
	c    *formerCluster
	heir int
	// On the store of node-1 these are as node-1 left them; the leader of
	// today has changed every one of them, or made it.
	joined, replayed, named                             string // waiting for node-1; finished since
	cancelled, finished                                 string // ended under node-1
	looksWaiting                                        string // waiting for node-1; held by a worker since
	unknown                                             []string
	nacked, beaten, abandoned, deferred, progressed     string // made and claimed since
	toCancel, toRequeue, toDelete, inBatch, onTheStream string
	// owed is the callback of a task that ended since.
	owed string
}

// prepare builds the world while node-1 leads, cuts node-1 off and lets the
// leader of the others go on.
func (c *formerCluster) prepare() *formerWorld {
	c.t.Helper()
	w := &formerWorld{c: c}
	c.makeFormerLead()
	c.waitFormed()
	first := formerNode

	waited := counterValue(c.t, "codeq_leadership_waits_total")
	w.joined = c.task(first, "FORMER_JOIN", map[string]any{"deduplicationKey": formerDedup})
	w.replayed = c.task(first, "FORMER_REPLAY", map[string]any{"idempotencyKey": formerKey})
	w.named = c.task(first, "FORMER_NAMED", map[string]any{fwdTaskID: formerName})
	w.cancelled = c.task(first, "FORMER_CANCELLED", nil)
	c.expect(c.call(first, http.MethodPost, pathTasks+"/"+w.cancelled+"/cancel", fwdToken, nil, nil), http.StatusOK, "", "cancel under node-1")
	w.finished = c.task(first, "FORMER_FINISHED", nil)
	c.take(first, "FORMER_FINISHED", w.finished)
	c.finish(first, w.finished)
	w.looksWaiting = c.task(first, "FORMER_WAITING", nil)
	c.expect(c.call(first, http.MethodPost, pathAdminQueues+"/FORMER_PAUSED/pause", fwdToken, nil, nil), http.StatusOK, "", "pause under node-1")
	c.expect(c.call(first, http.MethodPut, pathAdmin+"/topics/"+formerTopic, fwdToken, formerPolicy(5), nil), http.StatusCreated, "", "topic under node-1")
	c.subscribe(first, fanBilling)
	c.publish(first, map[string]any{keyMessageID: formerMessage}, fanBilling)
	c.expect(c.call(first, http.MethodPut, topicPath(formerSilent), fwdToken, formerPolicy(5), nil), http.StatusCreated, "", "topic without subscriptions under node-1")
	c.expect(c.call(first, http.MethodPut, pathSchedules+"/"+formerSchedule, fwdToken, formerCron("@yearly"), nil), http.StatusCreated, "", "schedule under node-1")
	// Each of these requests wrote, and a write that a majority takes is its
	// confirmation: none of them waited for a round.
	if got := counterValue(c.t, "codeq_leadership_waits_total") - waited; got != 0 {
		c.t.Errorf("%v answers of requests that wrote waited for a majority to be asked", got)
	}
	// The followers have it all before they are left alone.
	for _, node := range []int{1, 2} {
		wait.Until(c.t, wait.DefaultTimeout, c.nodes[node].id+" to have the schedule", func() bool {
			return c.call(node, http.MethodGet, pathSchedules+"/"+formerSchedule, fwdToken, nil, nil).status == http.StatusOK
		})
	}

	w.heir = c.cutOff()
	heir := w.heir
	c.mustLead("after the others elected " + c.nodes[heir].id)
	for _, done := range []struct{ command, id string }{{"FORMER_JOIN", w.joined}, {"FORMER_REPLAY", w.replayed}, {"FORMER_NAMED", w.named}} {
		c.take(heir, done.command, done.id)
		c.finish(heir, done.id)
	}
	c.take(heir, "FORMER_WAITING", w.looksWaiting)
	held := func(command string) string {
		id := c.task(heir, command, nil)
		c.take(heir, command, id)
		return id
	}
	w.nacked, w.beaten, w.abandoned = held("FORMER_NACK"), held("FORMER_HEARTBEAT"), held("FORMER_ABANDON")
	w.deferred, w.progressed = held("FORMER_DEFER"), held("FORMER_PROGRESS")
	w.inBatch, w.onTheStream = held("FORMER_BATCH"), held("FORMER_STREAM")
	for range unknownTasks {
		w.unknown = append(w.unknown, held("FORMER_STREAMS"))
	}
	hook := newEventReceiver(c.t, http.StatusServiceUnavailable)
	told := c.task(heir, "FORMER_TOLD", map[string]any{keyWebhook: hook.url})
	c.take(heir, "FORMER_TOLD", told)
	c.finish(heir, told)
	w.owed = hook.wait(c.t, told, 1)[0].eventID()
	w.toCancel = c.task(heir, "FORMER_TO_CANCEL", nil)
	w.toRequeue, w.toDelete = c.task(heir, "FORMER_TO_REQUEUE", nil), c.task(heir, "FORMER_TO_DELETE", nil)
	c.task(heir, formerQueue, nil)
	c.expect(c.call(heir, http.MethodPost, pathAdminQueues+"/FORMER_PAUSED/resume", fwdToken, nil, nil), http.StatusOK, "", "resume under the new leader")
	c.expect(c.call(heir, http.MethodPost, pathAdminQueues+"/FORMER_RUNNING/pause", fwdToken, nil, nil), http.StatusOK, "", "pause under the new leader")
	c.expect(c.call(heir, http.MethodPut, pathAdmin+"/topics/"+formerTopic, fwdToken, formerPolicy(7), nil), http.StatusOK, "", "topic under the new leader")
	c.expect(c.call(heir, http.MethodPut, pathSchedules+"/"+formerSchedule, fwdToken, formerCron("@monthly"), nil), http.StatusOK, "", "schedule under the new leader")
	c.expect(c.call(heir, http.MethodPut, subscriptionPath(fanTopic, fanBilling), fwdToken, formerPolicy(7), nil), http.StatusOK, "", "subscription under the new leader")
	c.expect(c.call(heir, http.MethodPost, queuePath(fanQueue)+"/purge?state=ready", fwdToken, nil, nil), http.StatusOK, "", "purge of the subscription under the new leader")
	c.expect(c.call(heir, http.MethodPut, subscriptionPath(formerSilent, fanBilling), fwdToken, formerPolicy(5), nil), http.StatusCreated, "", "first subscription under the new leader")
	c.mustLead("while the others went on")
	return w
}

func formerPolicy(attempts int) map[string]any {
	return map[string]any{"priorityTiers": []int{0, 3}, "maxAttempts": attempts, "deadLetterTopicRef": formerTopic + "-dlq", "retentionSeconds": 3600}
}

func formerCron(cron string) map[string]any {
	return map[string]any{keyCron: cron, keyCommand: "FORMER_SCHEDULED"}
}

// probes lists what node-1 is asked over HTTP. Its store answers each of them
// without a commit, and wrongly.
func (w *formerWorld) probes() []probe {
	create := func(command string, more map[string]any) map[string]any {
		body := map[string]any{keyCommand: command, keyPayload: map[string]any{"k": "v"}}
		for key, value := range more {
			body[key] = value
		}
		return body
	}
	task := func(id, action string) string { return pathTasks + "/" + id + "/" + action }
	done := map[string]any{"status": "COMPLETED", "result": map[string]any{"ok": true}}
	return []probe{
		{"a create that joins a task which has finished since", http.MethodPost, pathTasks, create("FORMER_JOIN", map[string]any{"deduplicationKey": formerDedup}), http.StatusAccepted},
		{"the replay of an idempotency key whose task has finished since", http.MethodPost, pathTasks, create("FORMER_REPLAY", map[string]any{"idempotencyKey": formerKey}), http.StatusAccepted},
		{"the replay of a task ID whose task has finished since", http.MethodPost, pathTasks, create("FORMER_NAMED", map[string]any{fwdTaskID: formerName}), http.StatusAccepted},
		{"a batch of creates that write nothing", http.MethodPost, fwdBatchPath, map[string]any{"tasks": []any{
			create("FORMER_JOIN", map[string]any{"deduplicationKey": formerDedup}), create("FORMER_REPLAY", map[string]any{"idempotencyKey": formerKey}),
		}}, http.StatusOK},
		{"the cancel of a task made since", http.MethodPost, task(w.toCancel, "cancel"), nil, http.StatusNotFound},
		{"a second cancel", http.MethodPost, task(w.cancelled, "cancel"), nil, http.StatusOK},
		{"the cancel of a finished task", http.MethodPost, task(w.finished, "cancel"), nil, http.StatusConflict},
		{"the result of a task that a worker got since", http.MethodPost, task(w.looksWaiting, "result"), done, http.StatusConflict},
		{"a batch of results for tasks made since", http.MethodPost, fwdBatchResult, map[string]any{fwdResults: []any{
			map[string]any{fwdTaskID: w.inBatch, "status": "COMPLETED", "result": map[string]any{"ok": true}},
		}}, http.StatusOK},
		{"the nack of a task made since", http.MethodPost, task(w.nacked, "nack"), map[string]any{fwdDelay: 1}, http.StatusNotFound},
		{"the heartbeat of a task made since", http.MethodPost, task(w.beaten, "heartbeat"), map[string]any{fwdExtend: 30}, http.StatusNotFound},
		{"the abandon of a task made since", http.MethodPost, task(w.abandoned, "abandon"), nil, http.StatusNotFound},
		{"the deferral of a task made since", http.MethodPost, task(w.deferred, "defer"), map[string]any{fwdDelay: 1}, http.StatusNotFound},
		{"the progress of a task made since", http.MethodPost, task(w.progressed, "progress"), map[string]any{"progress": map[string]any{"done": 1}}, http.StatusNotFound},
		{"the pause of a queue that was resumed since", http.MethodPost, pathAdminQueues + "/FORMER_PAUSED/pause", nil, http.StatusOK},
		{"the resume of a queue that was paused since", http.MethodPost, pathAdminQueues + "/FORMER_RUNNING/resume", nil, http.StatusOK},
		{"the purge of a queue that was filled since", http.MethodPost, pathAdminQueues + "/" + formerQueue + "/purge?state=ready", nil, http.StatusOK},
		{"the requeue of dead letters, of which there are none", http.MethodPost, pathAdminQueues + "/" + formerQueue + "/dlq/requeue", nil, http.StatusOK},
		{"the requeue of a task made since", http.MethodPost, pathAdmin + "/tasks/" + w.toRequeue + "/requeue", nil, http.StatusNotFound},
		{"the deletion of a task made since", http.MethodDelete, pathAdmin + "/tasks/" + w.toDelete, nil, http.StatusNotFound},
		{"the redelivery of a callback that is owed since", http.MethodPost, pathCallbacks + "/" + w.owed + "/redeliver", nil, http.StatusNotFound},
		{"a topic that was changed since, as it was", http.MethodPut, pathAdmin + "/topics/" + formerTopic, formerPolicy(5), http.StatusOK},
		{"a schedule that was changed since, as it was", http.MethodPut, pathSchedules + "/" + formerSchedule, formerCron("@yearly"), http.StatusOK},
		{"a subscription that was changed since, as it was", http.MethodPut, subscriptionPath(fanTopic, fanBilling), limitedPolicy(nil), http.StatusOK},
		{"the deletion of a subscription made since", http.MethodDelete, subscriptionPath(formerSilent, fanBilling) + confirmDelete, nil, http.StatusNoContent},
		{"a publish to a topic that got its first subscription since", http.MethodPost, publishPath(formerSilent), message(nil), http.StatusAccepted},
		{"the repeat of a message whose task was purged since", http.MethodPost, publishPath(fanTopic), message(map[string]any{keyMessageID: formerMessage}), http.StatusAccepted},
	}
}

// answer is what node-1 said to one probe.
type answer struct {
	probe
	got fwdResp
}

// askAll sends every probe to node-1 at once: together they wait for one
// confirmation, or two when some arrive after the first has begun.
func (w *formerWorld) askAll(probes []probe) []answer {
	answers := make([]answer, len(probes))
	var wg sync.WaitGroup
	for i, p := range probes {
		wg.Go(func() {
			answers[i] = answer{probe: p, got: w.c.call(formerNode, p.method, p.path, fwdToken, p.body, nil)}
		})
	}
	wg.Wait()
	return answers
}

// TestAFormerLeaderAnswersNothingFromItsStore is the deterministic half of
// #884. The scenario TestChaos_PauseLeader stops the process of a real leader.
func TestAFormerLeaderAnswersNothingFromItsStore(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := startFormerCluster(t)
	w := c.prepare()

	// What administrators did so far is in the audit trail: on node-1 before it
	// was cut off, and on the leader since.
	recorded := len(c.auditTrail(w.heir))
	if recorded == 0 {
		t.Fatal("the audit trail is empty, so this test shows nothing about it")
	}
	unwritten := counterValue(t, "codeq_audit_write_failures_total")

	producerStream, workerStream := w.openStreams()
	asked := w.askStreams(producerStream, workerStream)
	for _, a := range w.askAll(w.probes()) {
		if a.got.status != http.StatusServiceUnavailable || a.got.body["error"] != fwdUnavailable {
			t.Errorf("%s: node-1 answered %d %s; its store stands for %d, and nobody confirmed that it leads", a.name, a.got.status, a.got.raw, a.old)
			continue
		}
		if a.got.header.Get(fwdRetryAfter) != "1" {
			t.Errorf("%s: the refusal does not say when to try again", a.name)
		}
	}
	for name, code := range asked.await(t) {
		if code != fwdUnavailable {
			t.Errorf("%s: node-1 acknowledged with %q, want %q: nobody confirmed that it leads", name, code, fwdUnavailable)
		}
	}
	// node-1 did not try to write an audit record for what it refused. What its
	// store said, that a task is no dead letter, is not what the caller was
	// told, so there is nothing to record.
	if got := counterValue(t, "codeq_audit_write_failures_total") - unwritten; got != 0 {
		t.Errorf("node-1 tried to write %v audit records for what it refused, and could not", got)
	}
	c.mustLead("after it was asked")

	// Nothing of it was written, here or there: the tasks are as the leader
	// of today left them.
	for id, status := range map[string]string{w.joined: "COMPLETED", w.replayed: "COMPLETED", w.named: "COMPLETED", w.toCancel: "PENDING", w.looksWaiting: "IN_PROGRESS", w.nacked: "IN_PROGRESS"} {
		if got := c.call(w.heir, http.MethodGet, pathTasks+"/"+id, fwdToken, nil, nil); got.body[keyStatus] != status {
			t.Errorf("task %s is %v on the leader, want %s", id, got.body[keyStatus], status)
		}
	}

	// An administrative write that was refused leaves no record: the pause,
	// the purge, the topic and the others above did not happen.
	if got := len(c.auditTrail(w.heir)); got != recorded {
		t.Errorf("the audit trail of the leader has %d records, it had %d before node-1 was asked", got, recorded)
	}

	// The network is back. node-1 learns that it follows, and the same
	// requests reach the leader through it.
	c.heal()
	wait.Until(t, 20*time.Second, "node-1 to follow the leader of the others", func() bool {
		return !c.group(formerNode).IsLeader() && c.group(formerNode).LeaderHTTPAddr() == c.nodes[w.heir].server.URL
	})
	// Nor does a record of them turn up later, when node-1 has what the others
	// have.
	wait.Until(t, 20*time.Second, "node-1 to have the audit trail of the leader", func() bool {
		return len(c.auditTrail(formerNode)) >= recorded
	})
	for _, node := range []int{formerNode, w.heir} {
		if got := len(c.auditTrail(node)); got != recorded {
			t.Errorf("the audit trail of %s has %d records, want the %d of what was done", c.nodes[node].id, got, recorded)
		}
	}
	again := c.call(formerNode, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: "FORMER_JOIN", keyPayload: 1, "deduplicationKey": formerDedup}, nil)
	c.expect(again, http.StatusAccepted, "", "the create through node-1, once it follows")
	if again.body[keyID] == w.joined {
		t.Fatalf("the create joined %s, which is finished", w.joined)
	}
	if got := c.call(formerNode, http.MethodPost, pathTasks+"/"+w.toCancel+"/cancel", fwdToken, nil, nil); got.status != http.StatusOK || got.body[keyStatus] != "CANCELLED" {
		t.Fatalf("the cancel through node-1, once it follows: %d %s", got.status, got.raw)
	}
	sent := c.call(formerNode, http.MethodPost, publishPath(formerSilent), fwdToken, message(map[string]any{keyMessageID: "since"}), nil)
	if want := published("since", fanBilling); sent.status != http.StatusAccepted || sent.raw != want {
		t.Fatalf("the publish through node-1, once it follows: %d %s, want %s", sent.status, sent.raw, want)
	}
}

// ------------------------------------------------------------------ streams

// unknownTasks is how many messages of a worker formerStreamCases has, each of them
// about a task of its own.
const unknownTasks = 7

type formerStreams struct {
	answers chan [2]string // the message, and the code of its ack
	want    int
}

func (w *formerWorld) dial(addr string) *grpc.ClientConn {
	w.c.t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		w.c.t.Fatal(err)
	}
	w.c.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// openStreams opens both streams on node-1 and says hello.
func (w *formerWorld) openStreams() (producerv1.ProducerStream_StreamClient, workerv1.WorkerStream_StreamClient) {
	t := w.c.t
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	producer, err := producerv1.NewProducerStreamClient(w.dial(w.c.producer[formerNode])).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := producer.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: fwdToken}}}); err != nil {
		t.Fatal(err)
	}
	if hello, err := producer.Recv(); err != nil || hello.GetHelloAck() == nil {
		t.Fatalf("the producer stream of node-1 answered hello with %v, %v", hello, err)
	}
	worker, err := workerv1.NewWorkerStreamClient(w.dial(w.c.workers[formerNode])).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: fwdToken}}}); err != nil {
		t.Fatal(err)
	}
	if hello, err := worker.Recv(); err != nil || hello.GetHelloAck() == nil {
		t.Fatalf("the worker stream of node-1 answered hello with %v, %v", hello, err)
	}
	return producer, worker
}

// formerStreamCases names what a client can send on the two streams, and what
// node-1 is sent of it. A message without a case is one whose ack nobody
// confirms: see TestEveryStreamMessageIsConfirmedOrNot. The names from before
// v0.9.0 are served by the same code.
func formerStreamCases(w *formerWorld) map[string]any {
	create := func(seq uint64, command string) *producerv1.CreateTask {
		return &producerv1.CreateTask{Seq: seq, Command: command, Payload: []byte(`{"k":"v"}`), DeduplicationKey: formerDedup}
	}
	result := func(id string) *workerv1.Result {
		return &workerv1.Result{TaskId: id, Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)}
	}
	if w == nil {
		w = &formerWorld{unknown: make([]string, unknownTasks)}
	}
	unknown := w.unknown
	return map[string]any{
		"producer.create":       &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: create(1, "FORMER_JOIN")}},
		"producer.create_batch": &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_CreateBatch{CreateBatch: &producerv1.CreateTaskBatch{Tasks: []*producerv1.CreateTask{create(2, "FORMER_JOIN"), create(3, "FORMER_JOIN")}}}},
		"producer.publish":      &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Publish{Publish: &producerv1.Publish{Seq: 5, Topic: formerSilent, Payload: []byte(`{"k":"v"}`)}}},
		"producer.cancel":       &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Cancel{Cancel: &producerv1.CancelTask{Seq: 4, TaskId: w.cancelled}}},
		"worker.result":         &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: result(unknown[0])}},
		"worker.result_batch":   &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: &workerv1.ResultBatch{Results: []*workerv1.Result{result(unknown[1])}}}},
		"worker.nack":           &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Nack{Nack: &workerv1.Nack{TaskId: unknown[2], DelaySeconds: 1}}},
		"worker.defer":          &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Defer{Defer: &workerv1.Defer{TaskId: unknown[3], DelaySeconds: 1}}},
		"worker.heartbeat":      &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: unknown[4], ExtendSeconds: 30}}},
		"worker.abandon":        &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Abandon{Abandon: &workerv1.Abandon{TaskId: unknown[5]}}},
		"worker.progress":       &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Progress{Progress: &workerv1.Progress{TaskId: unknown[6], Value: []byte(`{"done":1}`)}}},
		// Not confirmed, each for its reason.
		"producer.hello": "opens the stream and reads no task",
		"worker.hello":   "opens the stream and reads no task",
		"worker.ready":   "a claim: the task it gets was leased with a commit, and when it finds none it goes on waiting",
	}
}

// askStreams sends every message of formerStreamCases to node-1 and collects
// the codes of the acks.
func (w *formerWorld) askStreams(producer producerv1.ProducerStream_StreamClient, worker workerv1.WorkerStream_StreamClient) *formerStreams {
	t := w.c.t
	t.Helper()
	s := &formerStreams{answers: make(chan [2]string, 32)}
	go func() {
		for {
			ev, err := producer.Recv()
			if err != nil {
				return
			}
			if ack := ev.GetCreateAck(); ack != nil {
				s.answers <- [2]string{"producer.create", ack.GetRefusal().GetCode()}
			}
			if ack := ev.GetPublishAck(); ack != nil {
				s.answers <- [2]string{"producer.publish", ack.GetRefusal().GetCode()}
			}
			if ack := ev.GetCancelAck(); ack != nil {
				s.answers <- [2]string{"producer.cancel", ack.GetRefusal().GetCode()}
			}
			for _, ack := range ev.GetCreateAckBatch().GetAcks() {
				s.answers <- [2]string{fmt.Sprintf("producer.create_batch #%d", ack.GetSeq()), ack.GetRefusal().GetCode()}
			}
		}
	}()
	go func() {
		for {
			ev, err := worker.Recv()
			if err != nil {
				return
			}
			switch {
			case ev.GetResultAck() != nil:
				s.answers <- [2]string{"worker.result", ev.GetResultAck().GetRefusal().GetCode()}
			case ev.GetResultAckBatch() != nil:
				for _, ack := range ev.GetResultAckBatch().GetAcks() {
					s.answers <- [2]string{"worker.result_batch", ack.GetRefusal().GetCode()}
				}
			case ev.GetNackAck() != nil:
				s.answers <- [2]string{"worker.nack", ev.GetNackAck().GetRefusal().GetCode()}
			case ev.GetDeferAck() != nil:
				s.answers <- [2]string{"worker.defer", ev.GetDeferAck().GetRefusal().GetCode()}
			case ev.GetHeartbeatAck() != nil:
				s.answers <- [2]string{"worker.heartbeat", ev.GetHeartbeatAck().GetRefusal().GetCode()}
			case ev.GetAbandonAck() != nil:
				s.answers <- [2]string{"worker.abandon", ev.GetAbandonAck().GetRefusal().GetCode()}
			case ev.GetProgressAck() != nil:
				s.answers <- [2]string{"worker.progress", ev.GetProgressAck().GetRefusal().GetCode()}
			}
		}
	}()
	for name, message := range formerStreamCases(w) {
		switch m := message.(type) {
		case *producerv1.ProducerEvent:
			if err := producer.Send(m); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			s.want++
		case *workerv1.WorkerEvent:
			if err := worker.Send(m); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			s.want++
		}
	}
	s.want++ // the batch of creates has two acks
	return s
}

// await returns the code of every ack by its message.
func (s *formerStreams) await(t *testing.T) map[string]string {
	t.Helper()
	codes := map[string]string{}
	for len(codes) < s.want {
		select {
		case answer := <-s.answers:
			codes[answer[0]] = answer[1]
		case <-time.After(30 * time.Second):
			t.Fatalf("node-1 acknowledged %d of %d messages: %v", len(codes), s.want, codes)
		}
	}
	return codes
}

// A message that a client can send has a case in formerStreamCases: it is
// sent to a former leader, or the table says why its answer needs no
// confirmation. A new message fails here until somebody has decided.
func TestEveryStreamMessageIsConfirmedOrNot(t *testing.T) {
	cases := formerStreamCases(nil)
	messages := append(clientMessages("worker", workerv1.File_codeq_worker_v1_worker_proto), clientMessages("producer", producerv1.File_codeq_producer_v1_producer_proto)...)
	for _, message := range messages {
		if _, decided := cases[message]; !decided {
			t.Errorf("%s has no case in formerStreamCases: is its ack decided from the store without a commit?", message)
		}
	}
	for name := range cases {
		if !slices.Contains(messages, name) {
			t.Errorf("formerStreamCases names %s, which is no message of either stream", name)
		}
	}
}

// ------------------------------------------------------------------- routes

// unconfirmed is a Raft group that this node takes itself to lead and that no
// majority confirms.
type unconfirmed struct{ asked atomic.Int32 }

func (*unconfirmed) RequireWriteLeader() error                  { return nil }
func (*unconfirmed) RequireCurrentLeader(context.Context) error { return nil }
func (*unconfirmed) LeadershipMark() leadership.Mark            { return leadership.Mark{Term: 1, Leads: true} }

func (g *unconfirmed) ConfirmLeadership(context.Context, leadership.Mark) error {
	g.asked.Add(1)
	return domain.ErrLeaderUnavailable
}

// answersUnconfirmed lists the routes that write and whose answer leaves a
// leader without a confirmation, each with its reason.
var answersUnconfirmed = map[string]string{
	"POST /v1/codeq/tasks/claim":       "a claim: the task it returns was leased with a commit, and when it finds none the worker asks again",
	"POST /v1/codeq/tasks/claim/batch": "a claim, as above",

	addsMember:     "changes the members of the group, which it fences with a write of its own",
	removesMember:  "changes the members of the group, as above",
	movesLead:      "hands the leadership over: the node that answers no longer leads, and says so itself",
	takesStep:      "one step of such a change, asked of this node by the leader that carries the change out",
	welcomesMember: "tells a node that it was added, which the node keeps in its own directory",

	"POST /v1/codeq/admin/cluster/backup": "a backup: a commit of every shard comes before what it sends, and an archive is too long to hold",

	"POST /v1/codeq/admin/cluster/node/transferred": "keeps the audit record of a transfer to this node, which only the node itself has to believe",
}

// Every route that writes holds its answer until the leadership is
// confirmed, or answersUnconfirmed says why it does not. A route that is added
// fails here until it has a gate that holds, or a reason.
//
// Each route gets a request that it refuses without a write, about something
// that is not there and with a body that is no JSON: an answer below 500 that
// a node gives only when it leads.
//
// A request has to come as far as its handler for that. One whose handler
// panics for want of something that the application of this test lacks is
// answered 500 by the recovery of the server, and has asked nobody whatever its
// route does. That fails here, for every route. A backup has no body to refuse:
// it is taken, and the answer is the archive.
func TestEveryWritingRouteConfirmsItsAnswerOrNot(t *testing.T) {
	group := &unconfirmed{}
	app := newWritingApp(t, leaderforward.New(leaderforward.Config{SelfID: "node-1", Groups: []leaderforward.Leadership{group}}))
	params := strings.NewReplacer(":id", "none", ":command", "NONE", ":topicName", "none", ":name", "none", ":group", "0")
	routes := map[string]bool{}
	for _, route := range app.engine.Routes() {
		key := route.Method + " " + route.Path
		routes[key] = true
		if route.Method == http.MethodGet {
			continue
		}
		reason, exempt := answersUnconfirmed[key]
		token := "operator"
		if write, known := app.writes[key]; known {
			token = write.token
		} else if !exempt {
			t.Errorf("%s: no request that writes; add one to newWritingApp", key)
			continue
		}
		req := httptest.NewRequest(route.Method, params.Replace(route.Path), strings.NewReader(`{"no JSON":`))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		group.asked.Store(0)
		panics := app.panics.Load()
		app.engine.ServeHTTP(rec, req)
		asked := group.asked.Load()
		switch {
		case app.panics.Load() != panics:
			t.Errorf("%s: its handler panicked, and the server answered %d %s for it; build what the route needs in newWritingApp", key, rec.Code, rec.Body.String())
		case key == takesBackup && (rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/x-tar"):
			t.Errorf("%s: answered %d %s, want the archive: a backup that does not begin shows nothing about what it asks", key, rec.Code, rec.Body.String())
		case exempt && asked != 0:
			t.Errorf("%s: its answer waited for the leadership to be confirmed, and answersUnconfirmed says it does not (%s)", key, reason)
		case !exempt && asked == 0:
			t.Errorf("%s: answered %d %s and nobody confirmed that this node leads; give the route a gate that holds its answer, or a reason in answersUnconfirmed", key, rec.Code, rec.Body.String())
		case !exempt && (rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"error":"leader_unavailable"`)):
			t.Errorf("%s: answered %d %s although nobody confirmed that this node leads", key, rec.Code, rec.Body.String())
		}
	}
	for key := range answersUnconfirmed {
		if !routes[key] {
			t.Errorf("answersUnconfirmed names %s, which is no route", key)
		}
	}
}
