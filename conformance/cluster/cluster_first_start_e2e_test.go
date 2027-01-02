package cluster

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// emptyMemberCluster is a cluster of three of which no node runs yet.
func emptyMemberCluster(t *testing.T, shards int) *memberCluster {
	t.Helper()
	c := &memberCluster{Cluster: suite.NewCluster(t), shards: shards}
	for _, n := range c.Nodes {
		c.RaftPeers[n.ID] = c.freeRaftAddr()
	}
	return c
}

// begin starts a node with the configuration it has for good.
func (c *memberCluster) begin(n *suite.Member) {
	c.T.Helper()
	c.Start(n, c.configured(n, nil))
}

// wipe empties the data directory of a node that is stopped.
func (c *memberCluster) wipe(n *suite.Member) {
	c.T.Helper()
	if err := os.RemoveAll(n.Dir); err != nil {
		c.T.Fatal(err)
	}
}

// expectUndecided waits until a node asks, and only these others have not answered.
func (c *memberCluster) expectUndecided(n *suite.Member, silent ...string) {
	c.T.Helper()
	waitNoMember(c.T, n.URL(), stillAsks(silent...), false)
	if r := n.Report(); r.Empty == nil || !*r.Empty {
		c.T.Fatalf("GET /version of %s does not say that it is empty: %+v", n.ID, r)
	}
}

// awaitOutside waits until a node knows that it has to be added.
func (c *memberCluster) awaitOutside(n *suite.Member) {
	c.T.Helper()
	wait.Until(c.T, wait.DefaultTimeout, n.ID+" to wait until it is added", func() bool {
		return unfit(c.T, n) == notAdded && !c.view(n).Undecided
	})
}

// awaitServing waits until every node of the cluster is a member of it.
func (c *memberCluster) awaitServing() {
	c.T.Helper()
	for _, n := range c.Nodes {
		suite.WaitReadiness(c.T, n.URL(), "/readyz", http.StatusOK, allWell)
	}
}

// A member that loses its data directory starts with the configuration it always
// had. The others tell it that it was there before, so it takes part in nothing, also
// when it is the node that forms a new cluster. An operator puts it back.
func TestAMemberThatLostItsDirectoryFindsOut(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	task, through := c.createTask(), c.Nodes[1]
	for _, lost := range []*suite.Member{c.Nodes[2], c.Nodes[0]} {
		lost.Stop()
		c.wipe(lost)
		for range 2 { // it finds out again after a restart
			c.begin(lost)
			c.awaitOutside(lost)
			expectNoMember(t, lost, "not-added", notAdded, "waits to be added")
			lost.Stop()
		}
		c.begin(lost)
		c.awaitOutside(lost)
		var (
			status int
			answer string
		)
		if !wait.Poll(30*time.Second, func() bool { // the lost one may have been the leader
			status, answer = c.operate(through, http.MethodPost, "/v1/codeq/admin/cluster/members", memberOf(lost), nil)
			return status != http.StatusServiceUnavailable
		}) || status != http.StatusConflict || !strings.Contains(answer, "remove "+lost.ID+" first") {
			t.Fatalf("add a voter that has lost its directory: %d %s", status, answer)
		}
		c.remove(through, lost.ID)
		c.add(through, lost)
		c.expectMembers(through, slices.Clone(c.Nodes)...)
		if status, answer := suite.DoJSON(t, t.Context(), http.MethodGet, lost.URL()+"/v1/codeq/tasks/"+task, "dev-token", nil, nil); status != http.StatusOK {
			t.Errorf("GET the task on %s: %d %s", lost.ID, status, answer)
		}
	}
}

// After the loss of every node one of them gets the state of a backup, and the others
// start with empty directories and the settings they always had. They learn from the
// restored one that they are no members, whoever starts first, and are added as they are.
func TestTheOthersFindOutThatTheirClusterIsRestored(t *testing.T) {
	node.Parallel(t)
	const shards = 2
	old := newMemberCluster(t, shards, lastingLead)
	tasks := old.createOn(old.leadsAll(old.Nodes[0]), 20)
	backup := old.backUp(old.Nodes[0], old.Nodes[0])
	for _, n := range old.Nodes {
		n.Stop()
	}

	c := emptyMemberCluster(t, shards)
	restored, early, late := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	c.begin(early)
	c.expectUndecided(early, restored.ID, late.ID)
	restoreInto(t, restored, backup)
	c.begin(restored)
	if r := restored.Report(); r.Empty == nil || *r.Empty {
		t.Errorf("a node with the state of a backup says that it is empty: %+v", r)
	}
	c.begin(late)
	for _, n := range []*suite.Member{early, late} {
		c.awaitOutside(n)
		c.add(restored, n)
	}
	c.expectMembers(restored, c.Nodes...)
	restored.Stop()
	for _, n := range []*suite.Member{early, late} {
		for _, id := range tasks {
			if status, answer := c.operate(n, http.MethodGet, "/v1/codeq/tasks/"+id, nil, nil); status != http.StatusOK {
				t.Fatalf("GET task %s of the backup on %s: %d %s", id, n.ID, status, answer)
			}
		}
	}
}

// node-3 has lost its directory and is being added again. It starts once more while it
// has a part of the state, with the configuration it always had, and still knows that it
// has to wait for the rest.
func TestANodeThatFoundOutKnowsItAfterARestart(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	one, lost := c.Nodes[0], c.Nodes[2]
	lost.Stop()
	c.wipe(lost)
	c.begin(lost)
	c.awaitOutside(lost)
	c.remove(one, lost.ID)
	welcomed, goOn := make(chan struct{}), make(chan struct{})
	lost.Meddle(welcomeAFarBehind(t, welcomed, goOn))
	given := make(chan int, 1)
	go func() {
		status, _ := c.operate(one, http.MethodPost, "/v1/codeq/admin/cluster/members?timeoutSeconds=1", memberOf(lost), nil)
		given <- status
	}()
	<-welcomed
	wait.Until(t, wait.DefaultTimeout, "node-3 to get the log", func() bool {
		return !slices.ContainsFunc(c.view(lost).Groups, func(g groupView) bool { return g.AppliedIndex == 0 })
	})
	if status := <-given; status == http.StatusOK {
		t.Fatal("node-3 was added before it had answered the welcome")
	}
	close(goOn)
	lost.Meddle(nil)

	c.Restart(lost, c.configured(lost, nil))
	if v := c.view(lost); !v.Joining || v.Undecided {
		t.Fatalf("node-3 says after its restart: %+v", v)
	}
	c.add(one, lost)
	c.expectMembers(lost, slices.Clone(c.Nodes)...)
}

// gate stands in front of a node for one other node, which gets no answer from it
// until the gate is open.
type gate struct {
	open   atomic.Bool
	server *httptest.Server
}

func newGate(t *testing.T, to string) *gate {
	t.Helper()
	target, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	g, forward := &gate{}, httputil.NewSingleHostReverseProxy(target)
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.open.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(g.server.Close)
	return g
}

// node-3 answers the others and gets no answer itself. They form the cluster without
// it, and it is a member all the same once it hears of that: nobody has to add it. The
// record of the cluster waits for it. If it did not, node-3 would take itself for a
// member that has lost its directory.
func TestAFoundingMemberCanHearOfItLate(t *testing.T) {
	node.Parallel(t)
	c := emptyMemberCluster(t, 2)
	three := c.Nodes[2]
	gates := map[string]*gate{three.ID: newGate(t, three.URL())}
	addrs := map[string]string{three.ID: three.URL()}
	for _, n := range c.Nodes[:2] {
		gates[n.ID] = newGate(t, n.URL())
		addrs[n.ID] = gates[n.ID].server.URL
		c.begin(n)
	}
	c.Start(three, c.configured(three, func(cfg *node.Settings) { cfg.Raft.PeerHTTPAddrs = addrs }))
	c.WaitWrites()
	waitRounds(c.Cluster, three)
	c.expectUndecided(three, c.Nodes[0].ID, c.Nodes[1].ID)
	requireUnformed(c.Cluster)

	for _, g := range gates {
		g.open.Store(true)
	}
	c.awaitServing()
	c.WaitFormed()
	c.expectMembers(three, slices.Clone(c.Nodes)...)
}

// node-4 gets no answer from the members yet, and an operator adds it already. The
// request says that the node is not ready. It works once the node knows what it is.
func TestANodeThatStillAsksCanBeAdded(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	addrs := map[string]string{}
	gates := make([]*gate, len(c.Nodes))
	for i, n := range c.Nodes {
		gates[i] = newGate(t, n.URL())
		addrs[n.ID] = gates[i].server.URL
	}
	four := c.newNode("node-4")
	c.Start(four, c.joining(four, c.freeRaftAddr(), func(cfg *node.Settings) {
		cfg.Raft.Join, cfg.Raft.PeerHTTPAddrs = nil, addrs
	}))
	c.expectUndecided(four, c.Nodes[0].ID, c.Nodes[1].ID, c.Nodes[2].ID)
	status, answer := c.operate(c.Nodes[1], http.MethodPost, "/v1/codeq/admin/cluster/members?timeoutSeconds=1", memberOf(four), nil)
	if status != http.StatusServiceUnavailable || !strings.Contains(answer, "member_not_ready") || !strings.Contains(answer, "still asks") {
		t.Errorf("add a node that still asks: %d %s", status, answer)
	}
	c.expectMembers(c.Nodes[1], c.Nodes...)

	for _, g := range gates {
		g.open.Store(true)
	}
	c.add(c.Nodes[1], four)
	c.expectMembers(four, append(slices.Clone(c.Nodes), four)...)
}

// node-4 has stored a task without Raft. It does not join a cluster that was formed
// before, whether raft.join says so or it finds out: the state of the cluster would
// take the place of the task. It knows that it is a cluster of its own, and says so
// when a member answers. When none does, the task alone keeps it from waiting to be
// added.
func TestANodeWithTasksOfItsOwnDoesNotJoin(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	n := c.newNode("node-4")
	alone := c.configured(n, func(cfg *node.Settings) { cfg.Raft = node.RaftSettings{} })
	c.Start(n, alone)
	var task struct {
		ID string `json:"id"`
	}
	if status, answer := suite.DoJSON(t, t.Context(), http.MethodPost, n.URL()+"/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, &task); status != http.StatusAccepted {
		t.Fatalf("create a task on %s without Raft: %d %s", n.ID, status, answer)
	}
	belongsElsewhere := foreign(n.Report().ClusterID, c.Nodes[0].Report().ClusterID)
	n.Stop()

	addr := c.freeRaftAddr()
	if err := c.TryStart(n, c.joining(n, addr, nil)); err == nil || !says(err.Error(), belongsElsewhere...) {
		t.Fatalf("start %s with raft.join: %v, want that it %q", n.ID, err, belongsElsewhere)
	}
	silent := httptest.NewServer(http.NotFoundHandler())
	silent.Close()
	err := c.TryStart(n, c.joining(n, addr, func(cfg *node.Settings) { cfg.Raft.Join = []string{silent.URL} }))
	if err == nil || !says(err.Error(), "the data directory holds tasks from before this node had raft.enabled, and "+silent.URL+" is a member") {
		t.Fatalf("start %s with raft.join and no member that answers: %v, want that it has tasks and %s is a member", n.ID, err, silent.URL)
	}
	err = c.TryStart(n, c.joining(n, addr, func(cfg *node.Settings) {
		cfg.Raft.Join, cfg.Raft.PeerHTTPAddrs, cfg.Raft.Bootstrap = nil, c.HTTPPeers, true
	}))
	said := ""
	if err == nil {
		said = awaitEnd(t, n)
	} else {
		said = err.Error()
	}
	if !says(said, belongsElsewhere...) {
		t.Fatalf("%s ends with %s, want that it %q", n.ID, said, belongsElsewhere)
	}

	c.Start(n, alone)
	if status, answer := suite.DoJSON(t, t.Context(), http.MethodGet, n.URL()+"/v1/codeq/tasks/"+task.ID, "dev-token", nil, nil); status != http.StatusOK {
		t.Errorf("GET the task of %s afterwards: %d %s", n.ID, status, answer)
	}
	n.Stop()
}

// The nodes of a new cluster start one after the other, and one of them again before
// the last one is there. The cluster forms when all are, and nobody has to do anything.
func TestAClusterFormsOnceItsNodesAreThere(t *testing.T) {
	node.Parallel(t)
	c := emptyMemberCluster(t, 2)
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	c.begin(one)
	c.expectUndecided(one, two.ID, three.ID)
	c.begin(two)
	c.expectUndecided(one, three.ID)
	c.expectUndecided(two, three.ID)
	expectRefusals(t, one, "still without an answer: node-3")
	c.Restart(one, c.configured(one, nil))
	waitRounds(c.Cluster, two) // the others ask each other a few times
	c.expectUndecided(one, three.ID)

	began := time.Now()
	c.begin(three)
	c.awaitServing()
	t.Logf("the cluster was ready %s after its last node had started", time.Since(began))
	c.WaitFormed()
	c.expectMembers(three, slices.Clone(c.Nodes)...)
}

// node-1 runs without raft.enabled at first, by mistake or because it had been a
// server of its own. It is a cluster of its own then, and the others do not take it for
// a member of a cluster that was formed before. Once its configuration is right, the
// three form one, which goes on with the ID that node-1 has.
func TestAClusterFormsWithAServerThatRanWithoutRaft(t *testing.T) {
	node.Parallel(t)
	c := emptyMemberCluster(t, 2)
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	c.Start(one, c.configured(one, func(cfg *node.Settings) { cfg.Raft = node.RaftSettings{} }))
	before := one.Report()
	if !before.Formed || before.ClusterID == "" || before.NodeID != "" {
		t.Fatalf("a server without Raft says %+v", before)
	}
	c.begin(two)
	c.begin(three)
	waitRounds(c.Cluster, two)
	waitRounds(c.Cluster, three)
	c.expectUndecided(two, one.ID)
	c.expectUndecided(three, one.ID)

	c.Restart(one, c.configured(one, nil))
	c.awaitServing()
	c.WaitFormed()
	c.expectMembers(three, slices.Clone(c.Nodes)...)
	if id := three.Report().ClusterID; id != before.ClusterID {
		t.Errorf("the cluster has the ID %s, want the one of node-1, %s", id, before.ClusterID)
	}
}

// Two of three nodes lose their directories while the third one is down. They do not
// form a new cluster, and wait to be added as soon as the third one is back. They do
// not elect it either: it may lack writes that only they had.
func TestNoSecondClusterWhileAMemberIsAway(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	for _, n := range c.Nodes {
		n.Stop()
	}
	for _, n := range []*suite.Member{one, two} {
		c.wipe(n)
		c.begin(n)
	}
	waitRounds(c.Cluster, one)
	waitRounds(c.Cluster, two)
	c.expectUndecided(one, three.ID)
	c.expectUndecided(two, three.ID)

	c.begin(three)
	c.awaitOutside(one)
	c.awaitOutside(two)
	if wait.Poll(3*time.Second, func() bool { return leads(three) }) { // the timeout for an election is one second
		t.Error("node-3 leads with the votes of members that have lost their directories")
	}
}
