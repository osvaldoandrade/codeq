package cluster

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// waitRounds waits until the others have asked a node who it is a few more
// times. The leader would have written the record of the cluster by then if
// that node did not hold it back.
func waitRounds(c *suite.Cluster, n *suite.Member) {
	c.T.Helper()
	target := n.Asked.Load() + 5
	wait.Until(c.T, 20*time.Second, "the others to ask "+n.ID+" who it is", func() bool { return n.Asked.Load() >= target })
}

// requireUnformed fails if a running node holds the record of the cluster.
func requireUnformed(c *suite.Cluster) {
	c.T.Helper()
	for _, n := range c.Nodes {
		if !n.Running() {
			continue
		}
		if r := n.Report(); r.Formed {
			c.T.Fatalf("%s holds the record of the cluster: %+v", n.ID, r)
		}
	}
}

// A cluster gets its record once every member has answered the leader, and a
// node holds it as soon as it has started again.
func TestAClusterGetsItsRecordAndANodeKeepsIt(t *testing.T) {
	node.Parallel(t)
	c := suite.NewCluster(t)
	for _, i := range []int{1, 2, 0} {
		c.Start(c.Nodes[i], nil)
	}
	c.WaitWrites()
	id := c.WaitFormed()

	n := c.Nodes[1]
	c.Restart(n, nil)
	if r := n.Report(); !r.Formed || r.ClusterID != id {
		t.Fatalf("a restarted node reports %+v, want the record of cluster %s", r, id)
	}
}

// A volume of another cluster is refused before Raft can mix the two logs.
func TestANodeOfAnotherClusterRefusesToJoin(t *testing.T) {
	node.Parallel(t)
	c := suite.NewCluster(t)
	c.Start(c.Nodes[1], nil)
	c.Start(c.Nodes[2], nil)
	c.Start(c.Nodes[0], nil)
	own := c.WaitFormed()

	// A node without Raft is a cluster of its own.
	stranger := c.Nodes[2]
	stranger.Stop()
	stranger.Dir = filepath.Join(t.TempDir(), "store")
	alone := suite.StartWith(t, node.Basic(stranger.Dir))
	other := alone.Report().ClusterID
	alone.Stop()

	met := foreign(other, own)
	err := c.TryStart(stranger, nil)
	if err == nil || !says(err.Error(), met...) || !says(err.Error(), " and peer ") {
		t.Fatalf("a directory of cluster %s in cluster %s: %v, want that it %q and names a peer", other, own, err, met)
	}
	// With nobody to ask, the node finds out from the record in the log.
	c.Start(stranger, func(cfg *node.Settings) { cfg.Raft.PeerHTTPAddrs = nil })
	if said := awaitEnd(t, stranger); !says(said, met...) {
		t.Fatalf("it ends with %s, want that it %q", said, met)
	}
}

// A node without Raft is a cluster of its own from its first start. As a Raft
// cluster of one, the same directory keeps the ID: its record goes through the
// log once.
func TestASingleVoterKeepsTheClusterOfItsDirectory(t *testing.T) {
	node.Parallel(t)
	path := filepath.Join(t.TempDir(), "store")
	single := suite.StartWith(t, node.Basic(path))
	before := single.Report()
	if !before.Formed || before.ClusterID == "" || before.NodeID != "" || before.DataFormat == 0 {
		t.Fatalf("a node without Raft reports %+v, want a cluster of its own at once", before)
	}
	single.Stop()

	cfg := node.Basic(path)
	cfg.Raft = node.RaftSettings{
		Enabled: true, SelfID: "node-1", BindAddr: node.Addresses(t, 1)[0], Bootstrap: true,
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	voter := suite.Launched(t, cfg)
	wait.Until(t, 10*time.Second, "the record to go through the log", func() bool { return voter.Report().Formed })
	if r := voter.Report(); r.ClusterID != before.ClusterID || r.NodeID != "node-1" {
		t.Fatalf("as a voter it reports %+v, want cluster %s", r, before.ClusterID)
	}
}
