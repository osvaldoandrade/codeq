package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const loadCommand = "MEMBERSHIP_LOAD"

// workload creates tasks and finishes them through a few nodes in turn, as clients do
// that try the next node when one does not answer. It remembers what the cluster
// has acknowledged.
type workload struct {
	client *http.Client
	urls   []string
	stop   context.CancelFunc
	ended  sync.WaitGroup

	mu sync.Mutex
	// created has every task with an acknowledged create, and whether an
	// acknowledged result has ended it.
	created map[string]bool
	// lastAck is when the last create was acknowledged, and longest the
	// longest time between two of them.
	lastAck time.Time
	longest time.Duration
	// twice has the creates that failed again when they were repeated once, each
	// with what the nodes said to it.
	twice []string
}

// startWorkload starts two producers and two workers, and waits until tasks go
// through.
func startWorkload(t *testing.T, through ...*suite.Member) *workload {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	l := &workload{
		client:  &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 8}},
		stop:    cancel,
		created: map[string]bool{},
		lastAck: time.Now(),
	}
	for _, n := range through {
		l.urls = append(l.urls, n.URL())
	}
	for i := range 2 {
		l.ended.Go(func() { l.produce(ctx, i) })
		l.ended.Go(func() { l.work(ctx, i) })
	}
	t.Cleanup(l.end)
	l.goesOn(t)
	return l
}

func (l *workload) end() {
	l.stop()
	l.ended.Wait()
	l.client.CloseIdleConnections()
}

// post sends one request and returns the status, or zero when there was no answer.
func (l *workload) post(ctx context.Context, url string, body any, out any) int {
	status, _ := l.ask(ctx, url, body, out)
	return status
}

// ask is post, and returns what a node said that did not do what it was asked: the code
// of its error, or why there was no answer.
func (l *workload) ask(ctx context.Context, url string, body any, out any) (status int, said string) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	resp, err := l.client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err.Error()
	}
	if out != nil {
		_ = json.Unmarshal(answer, out)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		var refusal struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(answer, &refusal)
		said = refusal.Error
	}
	return resp.StatusCode, said
}

// insist sends a request to one node after the other until one of them gives an
// answer that counts, and returns what the others said, each with its node and the time.
func (l *workload) insist(ctx context.Context, first int, path string, body any, counts func(status int) bool) (told []string) {
	for ctx.Err() == nil {
		node := (first + len(told)) % len(l.urls)
		status, said := l.ask(ctx, l.urls[node]+path, body, nil)
		if counts(status) {
			break
		}
		told = append(told, fmt.Sprintf("node %d at %s: %d %s", node+1, time.Now().Format("15:04:05.000"), status, said))
		pause(ctx)
	}
	return told
}

// pause is the rhythm of the load. It keeps a client from asking a node that is
// down in a tight loop.
func pause(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Millisecond):
	}
}

func (l *workload) produce(ctx context.Context, producer int) {
	for i := 0; ctx.Err() == nil; i++ {
		id := fmt.Sprintf("load-%d-%d", producer, i)
		told := l.insist(ctx, i, "/v1/codeq/tasks", map[string]any{"command": loadCommand, "payload": i, "taskId": id}, func(status int) bool {
			if status != http.StatusAccepted {
				return false
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			l.created[id] = l.created[id] || false
			l.longest = max(l.longest, time.Since(l.lastAck))
			l.lastAck = time.Now()
			return true
		})
		if len(told) > 1 {
			l.mu.Lock()
			l.twice = append(l.twice, id+" ("+strings.Join(told, "; ")+")")
			l.mu.Unlock()
		}
		pause(ctx)
	}
}

func (l *workload) work(ctx context.Context, worker int) {
	for i := worker; ctx.Err() == nil; i++ {
		var task struct {
			ID string `json:"id"`
		}
		if l.post(ctx, l.urls[i%len(l.urls)]+"/v1/codeq/tasks/claim", map[string]any{"commands": []string{loadCommand}, "leaseSeconds": 60}, &task) != http.StatusOK {
			pause(ctx)
			continue
		}
		l.insist(ctx, i, "/v1/codeq/tasks/"+task.ID+"/result", map[string]any{"status": "COMPLETED", "result": suite.OkResult}, func(status int) bool {
			if status == http.StatusOK {
				l.mu.Lock()
				defer l.mu.Unlock()
				l.created[task.ID] = true
			}
			// A conflict says that an attempt without an answer has ended it.
			return status == http.StatusOK || status == http.StatusConflict
		})
	}
}

// acknowledged returns how many tasks were created, and how many of them have
// ended.
func (l *workload) acknowledged() (created, ended int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, done := range l.created {
		created++
		if done {
			ended++
		}
	}
	return created, ended
}

// goesOn waits until more tasks were created and more have ended.
func (l *workload) goesOn(t *testing.T) {
	t.Helper()
	created, ended := l.acknowledged()
	wait.Until(t, 60*time.Second, "the load to go on", func() bool {
		nowCreated, nowEnded := l.acknowledged()
		return nowCreated >= created+10 && nowEnded >= ended+10
	})
}

// measure starts to look for the longest time without an acknowledged create, and
// gap returns it.
func (l *workload) measure() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.longest, l.lastAck = 0, time.Now()
}

// failedTwice returns the creates that were not acknowledged when they were repeated
// once, on another node, and what each node said to them.
func (l *workload) failedTwice() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.twice)
}

func (l *workload) gap() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return max(l.longest, time.Since(l.lastAck))
}

// expectKept ends the load and fails unless a node has every task that was
// acknowledged, and every result.
func (l *workload) expectKept(t *testing.T, on *suite.Member) {
	t.Helper()
	l.end()
	for id, ended := range l.created {
		var task struct {
			Status domain.TaskStatus `json:"status"`
		}
		var status int
		var answer string
		if !wait.Poll(20*time.Second, func() bool {
			status, answer = suite.DoJSON(t, context.Background(), http.MethodGet, on.URL()+"/v1/codeq/tasks/"+id, "dev-token", nil, &task)
			return status == http.StatusOK && (!ended || task.Status == domain.StatusCompleted)
		}) {
			t.Fatalf("task %s was acknowledged (ended: %t), and %s has %d %s", id, ended, on.ID, status, answer)
		}
	}
	created, ended := l.acknowledged()
	t.Logf("%s has all %d tasks, %d of them with a result", on.ID, created, ended)
}

// leaderOf returns the running node that leads a group.
func (c *memberCluster) leaderOf(group int, among ...*suite.Member) *suite.Member {
	c.T.Helper()
	var leader *suite.Member
	wait.Until(c.T, 30*time.Second, fmt.Sprintf("a leader of group %d", group), func() bool {
		for _, n := range among {
			if n.Running() && n.Leads(group) {
				leader = n
				return true
			}
		}
		return false
	})
	return leader
}

// giveLead makes a node the leader of one group.
func (c *memberCluster) giveLead(group int, to *suite.Member, among ...*suite.Member) {
	c.T.Helper()
	wait.Until(c.T, suite.Patience, fmt.Sprintf("%s to lead group %d", to.ID, group), func() bool {
		if to.Leads(group) {
			return true
		}
		suite.HandOver(c.T, c.leaderOf(group, among...).Node, group, to.ID)
		return false
	})
}

// trail returns the audit records that a node has, the oldest first, once the
// newest is one of an action on a target with a given outcome.
func (c *memberCluster) trail(on *suite.Member, action string, target string, outcome string) []adminclient.AuditRecord {
	c.T.Helper()
	var page auditPage
	wait.Until(c.T, suite.Patience, fmt.Sprintf("the record of %s %s on %s", action, target, on.ID), func() bool {
		page = auditPage{}
		status, _ := c.operate(on, http.MethodGet, "/v1/codeq/admin/audit?limit=500", nil, &page)
		if status != http.StatusOK || len(page.Records) == 0 {
			return false
		}
		newest := page.Records[0]
		return newest.Action == action && newest.Target == target && newest.Outcome == outcome
	})
	suite.ExpectDocumentedFacts(c.T, page.Records)
	for _, r := range page.Records {
		if r.Actor != "ops" || r.TenantID != "dev-tenant" || r.RequestID == "" {
			c.T.Errorf("a record does not say who has sent which request: %+v", r)
		}
	}
	slices.Reverse(page.Records)
	return page.Records
}

// did is what a record says about its action.
func did(r adminclient.AuditRecord) string {
	return strings.TrimSpace(fmt.Sprintf("%s %s %v %s", r.Target, r.Outcome, r.Detail, r.Code))
}

// A fourth node joins under load. Then it leads, and the nodes
// that know it from its record only forward to it. In the end it removes itself.
func TestANodeJoinsUnderLoadLeadsAndLeaves(t *testing.T) {
	node.Parallel(t)
	for name, layout := range map[string]struct{ mux, certificates bool }{
		"one listener":                             {mux: true},
		"a port for each group":                    {},
		"a port for each group, with certificates": {certificates: true},
	} {
		t.Run(name, func(t *testing.T) {
			certs := newClusterCerts(t)
			c := newMemberCluster(t, 2, func(cfg *node.Settings) {
				cfg.Raft.MuxEnabled, cfg.Raft.TrailingLogs = layout.mux, 1
				if layout.certificates {
					certs.mode(&suite.Member{ID: cfg.Raft.SelfID}, "strict", false)(cfg)
				}
			})
			one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
			l := startWorkload(t, one, two, three)
			four := c.newcomer("node-4", nil)
			if outcome := c.add(two, four); outcome.ID != four.ID {
				t.Fatalf("the add is %+v", outcome)
			}
			l.goesOn(t)
			c.expectMembers(three, one, two, three, four)
			suite.WaitReadiness(t, four.URL(), "/readyz", http.StatusOK, allWell)
			if again := c.add(three, four); again.Changed {
				t.Errorf("the repeated add is %+v", again)
			}

			// An election can take a lead away again on a busy machine. One can also have made
			// node-4 the leader already. Then a transfer has nothing to do and leaves no
			// record, so another node gets a lead for the next one.
			moved := false
			wait.Until(t, 60*time.Second, "a transfer to make node-4 the leader of every group", func() bool {
				moved = c.change(one, http.MethodPost, "/v1/codeq/admin/cluster/transfer", map[string]string{"to": four.ID}).Changed || moved
				if !moved {
					c.giveLead(0, two, one, two, three, four)
				}
				return moved && leadsEvery(four)
			})
			l.goesOn(t)

			if outcome := c.remove(four, four.ID); outcome.ID != four.ID {
				t.Fatalf("the removal is %+v", outcome)
			}
			wait.Until(t, suite.Patience, "node-4 to learn that it was removed", func() bool { return unfit(t, four) != "" })
			expectRefusals(t, four, "it was removed")
			l.goesOn(t)
			c.expectMembers(one, one, two, three)
			if again := c.remove(two, four.ID); again.Changed {
				t.Errorf("the repeated removal is %+v", again)
			}
			l.expectKept(t, c.leaderOf(0, c.Nodes...))

			// Each change has left one record, on whichever node it has ended. Only a
			// transfer was asked for as often as an election got in its way. The removal
			// was asked for again when a voter was too slow for it. Such an attempt has a
			// record of its own, as refused, or as partial once it has changed a group.
			trail := slices.DeleteFunc(c.trail(two, "cluster.member_remove", four.ID, "succeeded"), func(r adminclient.AuditRecord) bool {
				return r.Action == "cluster.member_remove" && r.Target == four.ID && r.Outcome != "succeeded"
			})
			added, transferred, removed := trail[0], trail[1:len(trail)-1], trail[len(trail)-1]
			if want := "node-4 succeeded map[groups:2 raftAddr:" + memberOf(four).RaftAddr + "]"; added.Action != "cluster.member_add" || did(added) != want {
				t.Errorf("the trail begins with %+v, want %s", added, want)
			}
			if want := "node-4 succeeded map[force:false groups:2]"; did(removed) != want {
				t.Errorf("the trail ends with %+v, want %s", removed, want)
			}
			if !slices.ContainsFunc(transferred, func(r adminclient.AuditRecord) bool { return r.Outcome == "succeeded" }) ||
				slices.ContainsFunc(transferred, func(r adminclient.AuditRecord) bool { return r.Action != "cluster.transfer" || r.Target != four.ID }) {
				t.Errorf("between the two the trail has %+v, want the transfer to node-4", transferred)
			}
		})
	}
}

// A node dies for good. It is removed while it is dead, and a new one with
// another ID takes its place. No task is lost on the way, whichever node died.
func TestADeadNodeIsReplacedUnderLoad(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	l := startWorkload(t, c.Nodes...)
	dead := c.leaderOf(0, c.Nodes...)
	dead.Stop()
	var alive []*suite.Member
	for _, n := range c.Nodes {
		if n != dead {
			alive = append(alive, n)
		}
	}
	l.goesOn(t)

	c.remove(alive[0], dead.ID)
	c.expectMembers(alive[1], alive...)
	four := c.newcomer("node-4", func(cfg *node.Settings) { cfg.Raft.Join = []string{alive[0].URL(), alive[1].URL()} })
	c.add(alive[1], four)
	l.goesOn(t)
	c.expectMembers(four, alive[0], alive[1], four)
	for _, g := range four.Status().Groups {
		if standing := g.Standing; standing != "voter" {
			t.Errorf("node-4 is %s", standing)
		}
	}
	l.expectKept(t, four)
}

// A removal that would leave too few voters is refused, and force gets as far as
// the voters that stay can still confirm it.
func TestARemovalLeavesAQuorum(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	refused := func(through *suite.Member, id, query, reason string) {
		t.Helper()
		var status int
		var answer string
		wait.Until(t, 60*time.Second, "an answer that is final", func() bool {
			status, answer = c.operate(through, http.MethodDelete, "/v1/codeq/admin/cluster/members/"+id+query, nil, nil)
			return status != http.StatusServiceUnavailable
		})
		if status != http.StatusConflict || !strings.Contains(answer, `"error":"quorum_at_risk"`) || !strings.Contains(answer, reason) {
			t.Fatalf("DELETE %s%s = %d %s, want 409 with %q", id, query, status, answer, reason)
		}
	}
	three.Stop()
	for _, query := range []string{"", "?force=true"} {
		refused(one, two.ID, query, "node-3 does not answer the leader")
	}
	c.Start(three, c.configured(three, nil))
	c.expectMembers(three, one, two, three)

	c.remove(one, three.ID)
	c.expectMembers(two, one, two)
	refused(one, two.ID, "", "force=true removes it all the same")
	c.change(two, http.MethodDelete, "/v1/codeq/admin/cluster/members/"+two.ID+"?force=true", nil)
	c.expectMembers(one, one)
	refused(one, one.ID, "?force=true", "node-1 is the only voter")
	c.WaitWrites()
	trail := c.trail(one, "cluster.member_remove", one.ID, "refused")
	if last := trail[len(trail)-1]; did(last) != "node-1 refused map[force:true] quorum_at_risk" {
		t.Errorf("the refusal has left %+v", last)
	}
}

// A transfer hands over what an election would have to decide after a timeout.
func TestATransferStopsTheWritesForAMoment(t *testing.T) {
	node.Parallel(t)
	const election = 5 * time.Second
	c := newMemberCluster(t, 2, func(cfg *node.Settings) {
		ms := int(election / time.Millisecond)
		cfg.Raft.HeartbeatMS, cfg.Raft.ElectionMS, cfg.Raft.LeaderLeaseMS = ms, ms, ms/2
	})
	l := startWorkload(t, c.Nodes...)
	l.measure()
	for _, n := range c.Nodes {
		if outcome := c.change(c.Nodes[0], http.MethodPost, "/v1/codeq/admin/cluster/transfer", map[string]string{"to": n.ID}); outcome.ID != n.ID {
			t.Fatalf("the transfer to %s is %+v", n.ID, outcome)
		}
		for i, g := range n.Status().Groups {
			if !g.IsLeader {
				t.Fatalf("%s does not lead group %d after the transfer", n.ID, i)
			}
		}
		l.goesOn(t)
	}
	// Without a name the leader picks the other node that suits best.
	last := c.Nodes[len(c.Nodes)-1]
	if outcome := c.change(last, http.MethodPost, "/v1/codeq/admin/cluster/transfer", nil); !outcome.Changed || outcome.ID == last.ID {
		t.Fatalf("a transfer away from %s is %+v", last.ID, outcome)
	}
	l.goesOn(t)
	gap := l.gap()
	t.Logf("the longest time without an acknowledged create over four transfers is %v", gap)
	if gap >= election {
		t.Errorf("no create was acknowledged for %v; a transfer needs no election timeout of %v", gap, election)
	}
	l.expectKept(t, last)
}

// The nodes get other HTTP addresses, as they do when their port changes or when
// they go over to TLS: one after the other starts again, with settings that name
// the new ones. The cluster has records by then, with the addresses from before. A
// node that was added knows the others by these alone, and by the new ones once
// somebody has added a node, or the same one once more.
func TestTheNodesGetOtherHTTPAddresses(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 1, nil)
	one, four := c.Nodes[0], c.newcomer("node-4", nil)
	c.add(one, four)

	moved, before := map[string]string{}, one.URL()
	for _, n := range c.Nodes {
		n.Move()
		moved[n.ID] = n.URL()
	}
	for _, n := range c.Nodes {
		c.Restart(n, c.configured(n, func(cfg *node.Settings) { cfg.Raft.PeerHTTPAddrs = moved }))
	}
	c.giveLead(0, one, append(slices.Clone(c.Nodes), four)...)
	creates := func(through *suite.Member) bool {
		status, _ := suite.DoJSON(t, t.Context(), http.MethodPost, through.URL()+"/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, nil)
		return status == http.StatusAccepted
	}
	for _, n := range c.Nodes {
		wait.Until(t, suite.Patience, n.ID+" to reach the leader", func() bool { return creates(n) })
	}
	if creates(four) && !leads(four) {
		t.Error("node-4 reaches the leader at an address that nobody has told it")
	}

	member := memberOf(one)
	member.HTTPAddr = before
	if status, answer := c.operate(one, http.MethodPost, "/v1/codeq/admin/cluster/members", member, nil); status != http.StatusConflict ||
		!strings.Contains(answer, "change the setting on every node that has it, or add the machine under a new ID") {
		t.Errorf("an address that the settings contradict: %d %s", status, answer)
	}
	if outcome := c.add(one, four); outcome.Changed {
		t.Errorf("node-4 is a member already: %+v", outcome)
	}
	wait.Until(t, suite.Patience, "node-4 to reach the leader", func() bool { return creates(four) })
}

// Nodes that do not fit are refused before anything changes.
func TestNodesThatCannotJoin(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	other := newMemberCluster(t, 2, nil)
	waits := c.newcomer("node-4", nil)
	oneShard := &memberCluster{Cluster: c.Cluster, shards: 1}
	small := oneShard.newcomer("node-5", nil)
	alone := c.newNode("node-6")
	c.Start(alone, c.joining(alone, c.freeRaftAddr(), func(cfg *node.Settings) { cfg.Raft.Enabled = false }))

	foreign := other.newcomer("node-8", nil)
	other.add(other.Nodes[0], foreign)
	founder := c.newNode("node-9")
	c.Start(founder, c.joining(founder, c.freeRaftAddr(), func(cfg *node.Settings) { cfg.Raft.Join = nil }))

	good := memberOf(waits)
	for name, tc := range map[string]struct {
		member adminclient.Member
		status int
		answer string
	}{
		"no HTTP address":           {adminclient.Member{ID: good.ID, RaftAddr: good.RaftAddr}, http.StatusBadRequest, `"field":"httpAddr"`},
		"no address for each group": {adminclient.Member{ID: good.ID, RaftAddr: "0.0.0.0:7000", HTTPAddr: good.HTTPAddr}, http.StatusBadRequest, `"field":"raftAddr"`},
		"the address of another":    {adminclient.Member{ID: good.ID, RaftAddr: good.RaftAddr, HTTPAddr: c.Nodes[1].URL()}, http.StatusConflict, "is the node node-2"},
		"another Raft address":      {adminclient.Member{ID: good.ID, RaftAddr: "127.0.0.1:19999", HTTPAddr: good.HTTPAddr}, http.StatusConflict, "it announces the Raft address " + good.RaftAddr},
		"a member of another":       {memberOf(foreign), http.StatusConflict, "its data directory belongs to cluster"},
		"the ID of a member":        {memberOf(other.Nodes[1]), http.StatusConflict, "says that node-2 is at " + c.Nodes[1].URL()},
		"another number of shards":  {memberOf(small), http.StatusConflict, "it has 1 shard groups and the cluster has 2"},
		"a server without Raft":     {memberOf(alone), http.StatusConflict, "answers without a node ID"},
		"a node that does not wait": {memberOf(founder), http.StatusConflict, "start it with raft.join and an empty data directory"},
		"nobody":                    {adminclient.Member{ID: "node-7", RaftAddr: "127.0.0.1:19998", HTTPAddr: "http://127.0.0.1:1"}, http.StatusServiceUnavailable, `"error":"member_not_ready"`},
	} {
		var status int
		var answer string
		wait.Poll(30*time.Second, func() bool {
			status, answer = c.operate(c.Nodes[2], http.MethodPost, "/v1/codeq/admin/cluster/members?timeoutSeconds=20", tc.member, nil)
			return !strings.Contains(answer, `"error":"leader_unavailable"`)
		})
		if status != tc.status || !strings.Contains(answer, tc.answer) {
			t.Errorf("%s: %d %s, want %d with %q", name, status, answer, tc.status, tc.answer)
		}
	}
	c.expectMembers(c.Nodes[0], c.Nodes...)
	// The one that does not wait says itself what it needs.
	waitNoMember(t, founder.URL(), notContacted, false)
	expectRefusals(t, founder, "one that is to join a cluster starts with raft.join")
}
