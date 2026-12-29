package server

import (
	"context"
	"errors"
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

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// emptyMemberCluster is a cluster of three of which no node runs yet.
func emptyMemberCluster(t *testing.T, shards int) *memberCluster {
	t.Helper()
	c := &memberCluster{versionCluster: newVersionCluster(t), shards: shards}
	for _, n := range c.nodes {
		c.raftPeers[n.id] = c.freeRaftAddr()
	}
	return c
}

// begin starts a node with the configuration it has for good.
func (c *memberCluster) begin(n *versionNode) {
	c.t.Helper()
	c.start(n, current, c.configured(n, nil))
}

// wipe empties the data directory of a node that is stopped.
func (c *memberCluster) wipe(n *versionNode) {
	c.t.Helper()
	if err := os.RemoveAll(n.dir); err != nil {
		c.t.Fatal(err)
	}
}

// expectUndecided waits until a node asks, and only these others have not answered.
func (c *memberCluster) expectUndecided(n *versionNode, silent ...string) {
	c.t.Helper()
	var last error
	if !wait.Poll(wait.DefaultTimeout, func() bool {
		var asking *membership.UndecidedError
		last = n.app.CheckServing()
		return errors.As(last, &asking) && slices.Equal(asking.Silent, silent)
	}) {
		c.t.Fatalf("%s says %v, want that it waits for %q", n.id, last, silent)
	}
	waitNoMember(c.t, n.server.URL, &membership.UndecidedError{Silent: silent}, false)
	if r := n.app.ClusterReport(); r.Empty == nil || !*r.Empty {
		c.t.Fatalf("GET /version of %s does not say that it is empty: %+v", n.id, r)
	}
}

// awaitOutside waits until a node knows that it has to be added.
func (c *memberCluster) awaitOutside(n *versionNode) {
	c.t.Helper()
	wait.Until(c.t, wait.DefaultTimeout, n.id+" to wait until it is added", func() bool {
		var not *membership.NotServingError
		return errors.As(n.app.CheckServing(), &not) && not.Standing == membership.NotAdded && !undecided(n)
	})
}

func undecided(n *versionNode) bool {
	var asking *membership.UndecidedError
	return errors.As(n.app.CheckServing(), &asking)
}

// awaitServing waits until every node of the cluster is a member of it.
func (c *memberCluster) awaitServing() {
	c.t.Helper()
	for _, n := range c.nodes {
		waitReadiness(c.t, n.server.URL, "/readyz", http.StatusOK, bodyReadyRaft)
	}
}

// stopWithFormat stops a node and expects a data format in its first store. A release
// before v0.8.0 starts with format 1 only.
func (c *memberCluster) stopWithFormat(n *versionNode, want int) {
	c.t.Helper()
	n.stop()
	stores, err := openPebbleShards(pebbleConfig{Path: n.dir, NumShards: c.shards}, testSizing(), openedDirectory(c.t, n.dir, c.shards), true)
	if err != nil {
		c.t.Fatal(err)
	}
	defer closePebbleDBs(stores)
	if m, _, err := datadir.ReadMarker(stores[0].Raw()); err != nil || m.FormatVersion != want {
		c.t.Fatalf("the first store of %s has format %d, want %d (%v)", n.id, m.FormatVersion, want, err)
	}
}

// A member that loses its data directory starts with the configuration it always
// had. The others tell it that it was there before, so it takes part in nothing, also
// when it is the node that forms a new cluster. An operator puts it back.
func TestAMemberThatLostItsDirectoryFindsOut(t *testing.T) {
	parallelCluster(t)
	c := newMemberCluster(t, 2, nil)
	task, through := c.createTask(), c.nodes[1]
	for _, lost := range []*versionNode{c.nodes[2], c.nodes[0]} {
		lost.stop()
		c.wipe(lost)
		for range 2 { // it finds out again after a restart
			c.begin(lost)
			c.awaitOutside(lost)
			expectNoMember(t, lost, membership.NotAdded, "waits to be added")
			lost.stop()
		}
		c.begin(lost)
		c.awaitOutside(lost)
		var (
			status int
			answer string
		)
		if !wait.Poll(30*time.Second, func() bool { // the lost one may have been the leader
			status, answer = c.operate(through, http.MethodPost, pathMembers, memberOf(lost), nil)
			return status != http.StatusServiceUnavailable
		}) || status != http.StatusConflict || !strings.Contains(answer, "remove "+lost.id+" first") {
			t.Fatalf("add a voter that has lost its directory: %d %s", status, answer)
		}
		c.remove(through, lost.id)
		c.add(through, lost)
		c.expectMembers(through, slices.Clone(c.nodes)...)
		if status, answer := doJSON(t, t.Context(), http.MethodGet, lost.server.URL+pathTasks+"/"+task, fwdToken, nil, nil); status != http.StatusOK {
			t.Errorf("GET the task on %s: %d %s", lost.id, status, answer)
		}
	}
}

// After the loss of every node one of them gets the state of a backup, and the others
// start with empty directories and the settings they always had. They learn from the
// restored one that they are no members, whoever starts first, and are added as they are.
func TestTheOthersFindOutThatTheirClusterIsRestored(t *testing.T) {
	parallelCluster(t)
	const shards = 2
	old := newMemberCluster(t, shards, lastingLead)
	tasks := old.createOn(old.leadsAll(old.nodes[0]), 20)
	backup := old.backUp(old.nodes[0], old.nodes[0])
	for _, n := range old.nodes {
		n.stop()
	}

	c := emptyMemberCluster(t, shards)
	restored, early, late := c.nodes[0], c.nodes[1], c.nodes[2]
	c.begin(early)
	c.expectUndecided(early, restored.id, late.id)
	restoreInto(t, restored, backup)
	c.begin(restored)
	if r := restored.app.ClusterReport(); r.Empty == nil || *r.Empty {
		t.Errorf("a node with the state of a backup says that it is empty: %+v", r)
	}
	c.begin(late)
	for _, n := range []*versionNode{early, late} {
		c.awaitOutside(n)
		c.add(restored, n)
	}
	c.expectMembers(restored, c.nodes...)
	restored.stop()
	for _, n := range []*versionNode{early, late} {
		for _, id := range tasks {
			if status, answer := c.operate(n, http.MethodGet, pathTasks+"/"+id, nil, nil); status != http.StatusOK {
				t.Fatalf("GET task %s of the backup on %s: %d %s", id, n.id, status, answer)
			}
		}
	}
}

// node-3 has lost its directory and is being added again. It starts once more while it
// has a part of the state, with the configuration it always had, and still knows that it
// has to wait for the rest.
func TestANodeThatFoundOutKnowsItAfterARestart(t *testing.T) {
	parallelCluster(t)
	c := newMemberCluster(t, 2, nil)
	one, lost := c.nodes[0], c.nodes[2]
	lost.stop()
	c.wipe(lost)
	c.begin(lost)
	c.awaitOutside(lost)
	c.remove(one, lost.id)
	c.onLeaders("add node-3", func(ctx context.Context, leader *raftpkg.DB) error {
		_, err := leader.AddNonvoter(ctx, lost.id, lost.app.Config.Raft.BindAddr, 0)
		return err
	})
	const more = 1 << 40 // entries than there are
	welcome := membership.Welcome{Began: new(uint64), Losses: []string{}, Terms: []uint64{1, 1}, Entries: []uint64{more, more}, Cluster: one.app.ClusterReport().ClusterID}
	if status, answer := c.operate(lost, http.MethodPost, pathCluster+"/node/welcome", welcome, nil); status != http.StatusOK {
		t.Fatalf("the welcome: %d %s", status, answer)
	}
	wait.Until(t, wait.DefaultTimeout, "node-3 to get the log", func() bool {
		return !slices.ContainsFunc(lost.groups(), func(g *raftpkg.DB) bool { return g.Progress().AppliedIndex == 0 })
	})

	c.restart(lost, current, c.configured(lost, nil))
	var node membership.Node
	if status, answer := c.operate(lost, http.MethodGet, pathCluster+"/node", nil, &node); status != http.StatusOK || !node.Joining || node.Undecided {
		t.Fatalf("node-3 says after its restart: %d %s", status, answer)
	}
	c.add(one, lost)
	c.expectMembers(lost, slices.Clone(c.nodes)...)
}

// node-3 loses its directory while an upgrade is not finished. The commands that
// replace it need the next cluster version, so the version rises without it.
func TestTheVersionRisesPastALostDirectory(t *testing.T) {
	parallelCluster(t)
	version := clusterversion.ClusterMembers.Since()
	pin, pinned := int(version)-1, true
	c := newMemberClusterAt(t, version-1, 1, func(cfg *config.Config) {
		if pinned && cfg.Raft.SelfID == topicNodeThree {
			cfg.Raft.MaxClusterVersion = &pin
		}
	})
	one, two, lost := c.nodes[0], c.nodes[1], c.nodes[2]
	lost.stop()
	c.wipe(lost)
	c.begin(lost)
	c.awaitOutside(lost)
	if status, answer := c.operate(one, http.MethodDelete, pathMembers+"/"+lost.id, nil, nil); status != http.StatusServiceUnavailable || !strings.Contains(answer, `"error":"feature_unavailable"`) {
		t.Errorf("remove the lost node below version %d: %d %s", version, status, answer)
	}

	pinned = false
	c.restart(lost, current, c.configured(lost, nil))
	newest := clusterversion.Build().Max
	wait.Until(t, 20*time.Second, "the others to reach the newest cluster version", func() bool {
		return one.app.ClusterReport().Current == newest && two.app.ClusterReport().Current == newest
	})
	c.remove(one, lost.id)
	c.add(one, lost)
	c.waitVersion(newest)
	c.expectMembers(lost, slices.Clone(c.nodes)...)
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
// version of the cluster waits for it. If it did not, node-3 would take itself for a
// member that has lost its directory.
func TestAFoundingMemberCanHearOfItLate(t *testing.T) {
	parallelCluster(t)
	c := emptyMemberCluster(t, 2)
	three := c.nodes[2]
	gates := map[string]*gate{three.id: newGate(t, three.server.URL)}
	addrs := map[string]string{three.id: three.server.URL}
	for _, n := range c.nodes[:2] {
		gates[n.id] = newGate(t, n.server.URL)
		addrs[n.id] = gates[n.id].server.URL
		c.begin(n)
	}
	c.start(three, current, c.configured(three, func(cfg *config.Config) { cfg.Raft.PeerHTTPAddrs = addrs }))
	c.waitWrites()
	c.waitRounds(three)
	c.expectUndecided(three, c.nodes[0].id, c.nodes[1].id)
	c.requireVersion(0)

	for _, g := range gates {
		g.open.Store(true)
	}
	c.awaitServing()
	c.waitVersion(clusterversion.Build().Max)
	c.expectMembers(three, slices.Clone(c.nodes)...)
}

// node-4 gets no answer from the members yet, and an operator adds it already. The
// request says that the node is not ready. It works once the node knows what it is.
func TestANodeThatStillAsksCanBeAdded(t *testing.T) {
	parallelCluster(t)
	c := newMemberCluster(t, 2, nil)
	addrs := map[string]string{}
	gates := make([]*gate, len(c.nodes))
	for i, n := range c.nodes {
		gates[i] = newGate(t, n.server.URL)
		addrs[n.id] = gates[i].server.URL
	}
	four := c.newNode("node-4")
	c.start(four, current, c.joining(four, c.freeRaftAddr(), func(cfg *config.Config) {
		cfg.Raft.Join, cfg.Raft.PeerHTTPAddrs = nil, addrs
	}))
	c.expectUndecided(four, c.nodes[0].id, c.nodes[1].id, c.nodes[2].id)
	status, answer := c.operate(c.nodes[1], http.MethodPost, pathMembers+"?timeoutSeconds=1", memberOf(four), nil)
	if status != http.StatusServiceUnavailable || !strings.Contains(answer, "member_not_ready") || !strings.Contains(answer, "still asks") {
		t.Errorf("add a node that still asks: %d %s", status, answer)
	}
	c.expectMembers(c.nodes[1], c.nodes...)

	for _, g := range gates {
		g.open.Store(true)
	}
	c.add(c.nodes[1], four)
	c.expectMembers(four, append(slices.Clone(c.nodes), four)...)
}

// node-4 has stored a task without Raft. It does not join a cluster that was formed
// before, whether raft.join says so or it finds out: the state of the cluster would
// take the place of the task. A node of this release knows that it is a cluster of its
// own. One of a release that knows no clusters has only its task.
func TestANodeWithTasksOfItsOwnDoesNotJoin(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	var (
		own     *membership.OwnDataError
		foreign *clusterversion.ForeignClusterError
	)
	c := newMemberCluster(t, 2, nil)
	for id, tc := range map[string]struct {
		before build
		want   any
	}{"node-4": {current, &foreign}, "node-5": {buildOnly, &own}} {
		n := c.newNode(id)
		alone := c.configured(n, func(cfg *config.Config) { cfg.Raft = config.RaftConfig{} })
		c.start(n, tc.before, alone)
		var task struct {
			ID string `json:"id"`
		}
		if status, answer := doJSON(t, t.Context(), http.MethodPost, n.server.URL+pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, &task); status != http.StatusAccepted {
			t.Fatalf("create a task on %s without Raft: %d %s", id, status, answer)
		}
		n.stop()

		addr := c.freeRaftAddr()
		if err := c.tryStart(n, current, c.joining(n, addr, nil)); !errors.As(err, tc.want) {
			t.Fatalf("start %s with raft.join: %v, want a %T", id, err, tc.want)
		}
		err := c.tryStart(n, current, c.joining(n, addr, func(cfg *config.Config) {
			cfg.Raft.Join, cfg.Raft.PeerHTTPAddrs, cfg.Raft.Bootstrap = nil, c.httpPeers, true
		}))
		if err == nil {
			select {
			case err = <-n.app.Fatal:
			case <-time.After(wait.DefaultTimeout):
				t.Fatalf("%s goes on, and says %v", id, n.app.CheckServing())
			}
			n.stop()
		}
		if !errors.As(err, tc.want) {
			t.Fatalf("%s ends with %v, want a %T", id, err, tc.want)
		}

		c.start(n, tc.before, alone)
		if status, answer := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+task.ID, fwdToken, nil, nil); status != http.StatusOK {
			t.Errorf("GET the task of %s afterwards: %d %s", id, status, answer)
		}
		n.stop()
	}
}

// The nodes of a new cluster start one after the other, and one of them again before
// the last one is there. The cluster forms when all are, and nobody has to do anything.
func TestAClusterFormsOnceItsNodesAreThere(t *testing.T) {
	parallelCluster(t)
	c := emptyMemberCluster(t, 2)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	c.begin(one)
	c.expectUndecided(one, two.id, three.id)
	c.begin(two)
	c.expectUndecided(one, three.id)
	c.expectUndecided(two, three.id)
	expectRefusals(t, one, "still without an answer: node-3")
	c.restart(one, current, c.configured(one, nil))
	time.Sleep(askInterval + askInterval/2) // the others ask each other a few times
	c.expectUndecided(one, three.id)

	began := time.Now()
	c.begin(three)
	c.awaitServing()
	t.Logf("the cluster was ready %s after its last node had started", time.Since(began))
	c.waitVersion(clusterversion.Build().Max)
	c.expectMembers(three, slices.Clone(c.nodes)...)
}

// A node that asks may have been a member before. An older release would let it take
// part at once, so it must not start on the directory, however often the node has
// started. It may once the node has turned out to be new, or has stored something
// without Raft: that is nowhere else.
func TestNoOlderReleaseStartsForANodeThatAsks(t *testing.T) {
	parallelCluster(t)
	c := emptyMemberCluster(t, 2)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	for range 2 {
		c.begin(one)
		c.expectUndecided(one, two.id, three.id)
		c.stopWithFormat(one, 2)
	}
	c.start(one, current, c.configured(one, func(cfg *config.Config) { cfg.Raft = config.RaftConfig{} }))
	c.stopWithFormat(one, 1)
	c.begin(one)
	c.expectUndecided(one, two.id, three.id)
	c.stopWithFormat(one, 1)

	for range 2 { // they are members after a restart too
		for _, n := range c.nodes {
			c.begin(n)
		}
		c.awaitServing()
		for _, n := range c.nodes {
			c.stopWithFormat(n, 1)
		}
	}
}

// node-1 ends while it forms the cluster: one group has its first entry and the other
// does not. The next start forms the rest. It must not take the node for one that is
// being added, although it holds a part of the state only.
func TestTheNextStartFormsTheRestOfTheCluster(t *testing.T) {
	parallelCluster(t)
	c := emptyMemberCluster(t, 2)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	c.begin(one)
	c.expectUndecided(one, two.id, three.id)
	if err := one.groups()[1].Form(); err != nil { // so it cannot form this one again
		t.Fatal(err)
	}
	c.begin(two)
	c.begin(three)
	select {
	case err := <-one.app.Fatal:
		if !errors.Is(err, hraft.ErrCantBootstrap) {
			t.Fatalf("node-1 ends with %v", err)
		}
	case <-time.After(wait.DefaultTimeout):
		t.Fatalf("node-1 goes on, and says %v", one.app.CheckServing())
	}
	c.restart(one, current, c.configured(one, nil))
	c.awaitServing()
	c.waitVersion(clusterversion.Build().Max)
	c.expectMembers(three, slices.Clone(c.nodes)...)
}

// node-1 runs without raft.enabled at first, by mistake or because it had been a
// server of its own. It has a cluster version then, and the others do not take it for a
// member of a cluster that was formed before. Once its configuration is right, the
// three form one, which goes on with the ID that node-1 has.
func TestAClusterFormsWithAServerThatRanWithoutRaft(t *testing.T) {
	parallelCluster(t)
	c := emptyMemberCluster(t, 2)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	c.start(one, current, c.configured(one, func(cfg *config.Config) { cfg.Raft = config.RaftConfig{} }))
	before := one.app.ClusterReport()
	if before.Current == 0 || before.ClusterID == "" || !before.WithoutRaft() {
		t.Fatalf("a server without Raft says %+v", before)
	}
	c.begin(two)
	c.begin(three)
	c.waitRounds(two)
	c.waitRounds(three)
	c.expectUndecided(two, one.id)
	c.expectUndecided(three, one.id)

	c.restart(one, current, c.configured(one, nil))
	c.awaitServing()
	c.waitVersion(clusterversion.Build().Max)
	c.expectMembers(three, slices.Clone(c.nodes)...)
	if id := three.app.ClusterReport().ClusterID; id != before.ClusterID {
		t.Errorf("the cluster has the ID %s, want the one of node-1, %s", id, before.ClusterID)
	}
}

// Two of three nodes lose their directories while the third one is down. They do not
// form a new cluster, and wait to be added as soon as the third one is back. They do
// not elect it either: it may lack writes that only they had.
func TestNoSecondClusterWhileAMemberIsAway(t *testing.T) {
	parallelCluster(t)
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	for _, n := range c.nodes {
		n.stop()
	}
	for _, n := range []*versionNode{one, two} {
		c.wipe(n)
		c.begin(n)
	}
	time.Sleep(2 * askInterval)
	c.expectUndecided(one, three.id)
	c.expectUndecided(two, three.id)

	c.begin(three)
	c.awaitOutside(one)
	c.awaitOutside(two)
	if wait.Poll(3*time.Second, three.leads) { // the timeout for an election is one second
		t.Error("node-3 leads with the votes of members that have lost their directories")
	}
}
