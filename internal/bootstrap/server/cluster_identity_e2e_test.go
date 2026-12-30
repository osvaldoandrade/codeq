package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The in-process clusters of this package get their record within
// milliseconds instead of seconds.
func init() { recordRetry = 20 * time.Millisecond }

// versionNode is one member of a versionCluster. Its HTTP address and its
// data directory survive a restart.
type versionNode struct {
	id      string
	dir     string
	server  *httptest.Server
	handler atomic.Value // http.Handler of the running application
	asked   atomic.Int64 // GET /version requests of the other nodes
	app     *Application
}

func (n *versionNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/version" && r.Header.Get("Authorization") == "" {
		n.asked.Add(1)
	}
	h, _ := n.handler.Load().(http.HandlerFunc)
	if h == nil {
		// A follower that still takes this node for the leader passes the answer
		// on, so it is one that a client may get.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"leader_unavailable","message":"down"}`))
		return
	}
	h(w, r)
}

// stop shuts the node down as SIGTERM does.
func (n *versionNode) stop() {
	n.handler.Store(http.HandlerFunc(nil))
	if n.app != nil {
		_ = n.app.TracingShutdown(context.Background())
		n.app = nil
	}
}

// versionCluster is a Raft cluster whose nodes can be stopped and started one by
// one.
type versionCluster struct {
	t         *testing.T
	allowed   []string // what the test does not hold to the OpenAPI document
	raftPeers map[string]string
	httpPeers map[string]string
	nodes     []*versionNode
}

func newVersionCluster(t *testing.T) *versionCluster {
	t.Helper()
	c := &versionCluster{t: t, raftPeers: map[string]string{}, httpPeers: map[string]string{}}
	ports := pickThreeFreePorts(t)
	for i, id := range []string{topicNodeOne, topicNodeTwo, topicNodeThree} {
		n := &versionNode{id: id, dir: t.TempDir() + "/pebble"}
		n.server = httptest.NewServer(n)
		c.raftPeers[id], c.httpPeers[id] = "127.0.0.1:"+ports[i], n.server.URL
		c.nodes = append(c.nodes, n)
		t.Cleanup(func() { n.stop(); n.server.Close() })
	}
	return c
}

// config is the configuration of one node.
func (c *versionCluster) config(n *versionNode) *config.Config {
	cfg := newTopicPebbleConfig(c.t, n.dir)
	cfg.Raft = config.RaftConfig{
		Enabled: true, SelfID: n.id, BindAddr: c.raftPeers[n.id], Bootstrap: n == c.nodes[0], Peers: c.raftPeers, PeerHTTPAddrs: c.httpPeers,
		MuxEnabled: true, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	steadyTimeouts(&cfg.Raft)
	return cfg
}

// tryStart starts a node, after change has edited its configuration.
func (c *versionCluster) tryStart(n *versionNode, change func(*config.Config)) error {
	c.t.Helper()
	cfg := c.config(n)
	if change != nil {
		change(cfg)
	}
	if err := cfg.Validate(); err != nil {
		c.t.Fatalf("[%s] validate: %v", n.id, err)
	}
	app, err := NewApplication(cfg)
	if err != nil {
		return err
	}
	SetupMappings(app)
	n.app = app
	checked := openapi.Check(c.t, app.Engine)
	checked.Allow(c.allowed...)
	n.handler.Store(http.HandlerFunc(checked.ServeHTTP))
	return nil
}

func (c *versionCluster) start(n *versionNode, change func(*config.Config)) {
	c.t.Helper()
	if err := c.tryStart(n, change); err != nil {
		c.t.Fatalf("[%s] start: %v", n.id, err)
	}
}

// restart stops a node and starts it again on its directory.
func (c *versionCluster) restart(n *versionNode, change func(*config.Config)) {
	c.t.Helper()
	n.stop()
	c.start(n, change)
}

// waitWrites waits until some node of the cluster acknowledges a create,
// through whichever node leads.
func (c *versionCluster) waitWrites() {
	c.t.Helper()
	wait.Until(c.t, 20*time.Second, "the cluster to accept a write", func() bool {
		status, _ := doJSON(c.t, context.Background(), http.MethodPost, c.nodes[0].server.URL+pathTasks, fwdToken,
			map[string]any{keyCommand: fwdCommand, keyPayload: map[string]int{"n": 1}}, nil)
		return status == http.StatusAccepted
	})
}

// waitRounds waits until the others have asked a node who it is a few more
// times. The leader would have written the record of the cluster by then if
// that node did not hold it back.
func (c *versionCluster) waitRounds(n *versionNode) {
	c.t.Helper()
	target := n.asked.Load() + 5
	wait.Until(c.t, 20*time.Second, "the others to ask "+n.id+" who it is", func() bool { return n.asked.Load() >= target })
}

// requireUnformed fails if a running node holds the record of the cluster.
func (c *versionCluster) requireUnformed() {
	c.t.Helper()
	for _, n := range c.nodes {
		if n.app == nil {
			continue
		}
		if r := n.app.ClusterReport(); r.Formed {
			c.t.Fatalf("%s holds the record of the cluster: %+v", n.id, r)
		}
	}
}

// waitFormed waits until every node holds the record of the cluster and returns
// the ID of the cluster, which all of them name.
func (c *versionCluster) waitFormed() string {
	c.t.Helper()
	wait.Until(c.t, 20*time.Second, "every node to hold the record of the cluster", func() bool {
		for _, n := range c.nodes {
			if !n.app.ClusterReport().Formed {
				return false
			}
		}
		return true
	})
	id := c.nodes[0].app.ClusterReport().ClusterID
	for _, n := range c.nodes {
		if r := n.app.ClusterReport(); r.ClusterID != id || id == "" {
			c.t.Fatalf("%s belongs to cluster %q and %s to %q", c.nodes[0].id, id, n.id, r.ClusterID)
		}
	}
	return id
}

// A cluster gets its record once every member has answered the leader, and a
// node holds it as soon as it has started again.
func TestAClusterGetsItsRecordAndANodeKeepsIt(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := newVersionCluster(t)
	for _, i := range []int{1, 2, 0} {
		c.start(c.nodes[i], nil)
	}
	c.waitWrites()
	id := c.waitFormed()

	n := c.nodes[1]
	c.restart(n, nil)
	if r := n.app.ClusterReport(); !r.Formed || r.ClusterID != id {
		t.Fatalf("a restarted node reports %+v, want the record of cluster %s", r, id)
	}
}

// node-3 loses its directory and comes back empty with a build of another data
// format, under its old name. It has no HTTP address to ask the others at, so
// nothing stops it at its start, and the others still count it as a member. The
// Raft connections refuse it all the same: it gets no entry and no snapshot, hears
// of no leader, and is a voter of no group. The cluster goes on without it. With
// the build of the cluster the same start makes it a voter again.
func TestAnEmptyNodeOfAnotherDataFormatDoesNotBecomeAVoter(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := newVersionCluster(t)
	for _, i := range []int{1, 2, 0} {
		c.start(c.nodes[i], nil)
	}
	c.waitWrites()
	id := c.waitFormed()

	lost := c.nodes[2]
	votes := func() bool {
		return slices.ContainsFunc(lost.app.RaftGroups, func(g RaftGroupStatus) bool { return g.Standing() == membership.Voter })
	}
	hears := func() bool {
		leader, _ := lost.app.RaftGroups[0].LeaderInfo()
		return leader != "" || votes() || lost.app.ClusterReport().Formed
	}
	begin := func(format uint32) {
		t.Helper()
		lost.stop()
		if err := os.RemoveAll(lost.dir); err != nil {
			t.Fatal(err)
		}
		raftDataFormat = format
		defer func() { raftDataFormat = 0 }()
		c.start(lost, func(cfg *config.Config) { cfg.Raft.PeerHTTPAddrs = nil })
	}
	begin(datadir.FormatVersion + 1)
	c.waitWrites()
	if wait.Poll(3*time.Second, hears) {
		leader, _ := lost.app.RaftGroups[0].LeaderInfo()
		t.Fatalf("a node of another data format hears of the leader %q, is %s in its first group and reports %+v",
			leader, lost.app.RaftGroups[0].Standing(), lost.app.ClusterReport())
	}

	begin(datadir.FormatVersion)
	wait.Until(t, 20*time.Second, "the node to be a voter of every group with the build of the cluster", func() bool {
		return !slices.ContainsFunc(lost.app.RaftGroups, func(g RaftGroupStatus) bool { return g.Standing() != membership.Voter })
	})
	wait.Until(t, 20*time.Second, "the node to hold the record of the cluster", func() bool { return lost.app.ClusterReport().ClusterID == id })
}

// A volume of another cluster is refused before Raft can mix the two logs.
func TestANodeOfAnotherClusterRefusesToJoin(t *testing.T) {
	parallelCluster(t)
	c := newVersionCluster(t)
	c.start(c.nodes[1], nil)
	c.start(c.nodes[2], nil)
	c.start(c.nodes[0], nil)
	own := c.waitFormed()

	// A node without Raft is a cluster of its own.
	stranger := c.nodes[2]
	stranger.stop()
	stranger.dir = t.TempDir() + "/pebble"
	alone, err := NewApplication(newTopicPebbleConfig(t, stranger.dir))
	if err != nil {
		t.Fatal(err)
	}
	other := alone.ClusterReport().ClusterID
	if err := alone.TracingShutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	err = c.tryStart(stranger, nil)
	var foreign *clusterid.ForeignClusterError
	if !errors.As(err, &foreign) || foreign.Own != other || foreign.Other != own || foreign.Peer == "" {
		t.Fatalf("a directory of cluster %s in cluster %s: %v, want a ForeignClusterError that names a peer", other, own, err)
	}
	// With nobody to ask, the node finds out from the record in the log.
	c.start(stranger, func(cfg *config.Config) { cfg.Raft.PeerHTTPAddrs = nil })
	select {
	case err := <-stranger.app.Fatal:
		if !errors.As(err, &foreign) || foreign.Own != other || foreign.Other != own {
			t.Fatalf("Fatal = %v, want a ForeignClusterError", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a node of another cluster stayed")
	}
}

// Every shard of every node names the cluster, although only the first shard
// holds the record.
func TestEveryShardIsMarkedWithTheCluster(t *testing.T) {
	parallelCluster(t)
	c := newVersionCluster(t)
	sharded := func(cfg *config.Config) {
		cfg.PersistenceConfig = raftStorage(persistencePath(t, cfg), 3, false)
	}
	for _, i := range []int{1, 2, 0} {
		c.start(c.nodes[i], sharded)
	}
	id := c.waitFormed()
	for _, n := range c.nodes {
		n.stop()
		stores, err := openPebbleShards(pebbleConfig{Path: n.dir, NumShards: 3}, testSizing(), openedDirectory(t, n.dir, 3), true)
		if err != nil {
			t.Fatal(err)
		}
		for i, db := range stores {
			m, found, err := datadir.ReadMarker(db.Raw())
			if err != nil || !found || m.ClusterID != id || m.ShardIndex != i || m.NumShards != 3 {
				t.Errorf("%s shard %d: marker %+v, %t, %v; want cluster %s", n.id, i, m, found, err, id)
			}
		}
		closePebbleDBs(stores)
	}
}

// A node without Raft is a cluster of its own from its first start. As a Raft
// cluster of one, the same directory keeps the ID: its record goes through the
// log once.
func TestASingleVoterKeepsTheClusterOfItsDirectory(t *testing.T) {
	port := pickThreeFreePorts(t)[0]
	path := t.TempDir() + "/pebble"
	single, err := NewApplication(newTopicPebbleConfig(t, path))
	if err != nil {
		t.Fatal(err)
	}
	before := single.ClusterReport()
	if !before.Formed || before.ClusterID == "" || before.NodeID != "" || before.DataFormat != datadir.FormatVersion {
		t.Fatalf("a node without Raft reports %+v, want a cluster of its own at once", before)
	}
	if err := single.TracingShutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	cfg := newTopicPebbleConfig(t, path)
	cfg.Raft = config.RaftConfig{
		Enabled: true, SelfID: topicNodeOne, BindAddr: "127.0.0.1:" + port, Bootstrap: true,
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	voter, err := NewApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = voter.TracingShutdown(context.Background()) }()
	wait.Until(t, 10*time.Second, "the record to go through the log", func() bool { return voter.ClusterReport().Formed })
	if r := voter.ClusterReport(); r.ClusterID != before.ClusterID || r.NodeID != topicNodeOne {
		t.Fatalf("as a voter it reports %+v, want cluster %s", r, before.ClusterID)
	}
}
