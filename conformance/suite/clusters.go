package suite

import (
	"cmp"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// nodeIDs are the names of the first three nodes of each cluster.
var nodeIDs = []string{"node-1", "node-2", "node-3"}

// Storage returns the persistenceConfig of a node. Only a test that needs durable writes has
// them synced, which is what Raft does by default.
func Storage(path string, shards int, synced bool) json.RawMessage {
	storage, _ := json.Marshal(map[string]any{"path": path, "numShards": shards, "fsyncOnCommit": synced})
	return storage
}

// SteadyTimeouts has an election only when a leader is gone. They are as long as by default.
// A cluster gains nothing from shorter ones: the votes have to come in within one timeout, or
// the election starts over, and a busy machine has needed more than 300 ms for that.
func SteadyTimeouts(raft *node.RaftSettings) {
	raft.HeartbeatMS, raft.ElectionMS, raft.LeaderLeaseMS = 1000, 1000, 1000
}

// TrioNode is a node of a Trio.
type TrioNode struct {
	*node.Node
	ID     string
	trio   *Trio
	closed atomic.Bool
}

// Close ends the node and every connection to it. It does not come back.
func (n *TrioNode) Close() {
	if n.closed.Swap(true) {
		return
	}
	n.Unplug()
	n.Halt()
}

// Crash kills the node, which can tell the others nothing on its way out.
func (n *TrioNode) Crash() {
	if n.closed.Swap(true) {
		return
	}
	n.Kill()
	n.Unplug()
}

// WaitLeft waits until a node has ended that was sent one signal.
func (n *TrioNode) WaitLeft() {
	if status := n.Wait(); status != 0 {
		n.trio.T.Errorf("%s ends with %d\n%s", n.ID, status, n.Log())
	}
	n.closed.Store(true)
}

// Trio is a cluster of three nodes that pass on to the leader what only it can do.
type Trio struct {
	T     *testing.T
	Nodes []*TrioNode
}

// TrioOptions says how the nodes of a Trio are set up.
type TrioOptions struct {
	Shards int
	// HTTPPeers tells every node where the others have their HTTP API.
	HTTPPeers bool
	Base      func(t *testing.T) *node.Settings
	// Token, when set, is what the test asks a node for its state with.
	Token string
	// Raft, when set, changes the Raft settings of every node.
	Raft func(raft *node.RaftSettings)
}

// StartTrio starts a Trio. It does not wait for a leader.
func StartTrio(t *testing.T, options TrioOptions) *Trio {
	t.Helper()
	raftPeers, httpPeers := map[string]string{}, map[string]string{}
	for i, address := range node.Addresses(t, len(nodeIDs)) {
		raftPeers[nodeIDs[i]] = address
	}
	c := &Trio{T: t}
	for i, id := range nodeIDs {
		settings := options.Base(t)
		settings.PersistenceConfig = Storage(filepath.Join(t.TempDir(), "store"), options.Shards, false)
		settings.Raft = node.RaftSettings{
			Enabled: true, SelfID: id, BindAddr: raftPeers[id], Bootstrap: i == 0, Peers: raftPeers,
			MuxEnabled: true, CommitMS: 10, ApplyTimeoutSeconds: 3,
		}
		SteadyTimeouts(&settings.Raft)
		if options.HTTPPeers {
			settings.Raft.PeerHTTPAddrs = httpPeers
		}
		if options.Raft != nil {
			options.Raft(&settings.Raft)
		}
		n := &TrioNode{Node: node.Configured(t, settings), ID: id, trio: c}
		n.Token = cmp.Or(options.Token, n.Token)
		httpPeers[id] = n.URL()
		c.Nodes = append(c.Nodes, n)
	}
	t.Cleanup(func() { node.End(c.Nodes[0].Node, c.Nodes[1].Node, c.Nodes[2].Node) })
	for _, i := range []int{1, 2, 0} { // the others listen before node-1 forms the cluster
		if err := c.Nodes[i].Begin(); err != nil {
			t.Fatalf("%s: %v", nodeIDs[i], err)
		}
	}
	return c
}

// Running returns whether a node was not closed.
func (c *Trio) Running(i int) bool { return !c.Nodes[i].closed.Load() }

// Settled reports whether every live node knows a leader for every group, and returns how
// many groups each node leads. The nodes answer one after the other, and a lead that moves in
// between may be seen twice or not at all: then nothing is settled.
func (c *Trio) Settled() (leads []int, ok bool) {
	leads = make([]int, len(c.Nodes))
	led, all := 0, 0
	for i, n := range c.Nodes {
		if !c.Running(i) {
			continue
		}
		groups := n.Status().Groups
		if len(groups) == 0 {
			return nil, false
		}
		all = len(groups)
		for _, g := range groups {
			if g.LeaderID == "" {
				return nil, false
			}
			if g.IsLeader {
				leads[i]++
				led++
			}
		}
	}
	return leads, led == all
}

// WaitLeaderOfAll waits until one live node leads every group and every live follower agrees,
// and could take its place. It returns that node.
func (c *Trio) WaitLeaderOfAll(timeout time.Duration) (leader int) {
	c.T.Helper()
	leader = -1
	wait.Until(c.T, timeout, "a single leader of every group", func() bool {
		leads, ok := c.Settled()
		if !ok {
			return false
		}
		for i, n := range leads {
			if n > 0 && n == c.Nodes[i].Status().NumGroups && c.followersAgree(i) {
				leader = i
				return true
			}
		}
		return false
	})
	return leader
}

func (c *Trio) followersAgree(leader int) bool {
	want := c.Nodes[leader].URL()
	for _, i := range c.Others(leader) {
		if !c.Nodes[i].KnowsMembers() {
			return false
		}
		if c.Nodes[i].Settings.Raft.PeerHTTPAddrs == nil {
			continue
		}
		if slices.ContainsFunc(c.Nodes[i].Status().Groups, func(g node.Standing) bool { return g.LeaderHTTPAddr != want }) {
			return false
		}
	}
	return true
}

// Others returns the live nodes but for one.
func (c *Trio) Others(leader int) []int {
	out := []int{}
	for i := range c.Nodes {
		if i != leader && c.Running(i) {
			out = append(out, i)
		}
	}
	return out
}

// StopLeaderOfAll ends the node that leads every group. Once the two that are left know the
// new leader of each group, it returns them and how many groups every node leads. The groups
// elect it one by one, so the two usually share them.
func (c *Trio) StopLeaderOfAll(first int) (left, leads []int) {
	c.T.Helper()
	c.Nodes[first].Close()
	left = c.Others(first)
	wait.Until(c.T, electionTimeout, "both to know the new leader of every group", func() bool {
		var known bool
		leads, known = c.Settled()
		for _, i := range left {
			if slices.ContainsFunc(c.Nodes[i].Status().Groups, func(g node.Standing) bool { return g.LeaderID == c.Nodes[first].ID }) {
				return false
			}
		}
		return known
	})
	c.T.Logf("groups led by each node: %v", leads)
	return left, leads
}

// Patience is how long a test waits for what has to come, and electionTimeout for a leader. A
// wait that goes well costs nothing of it. Ten seconds are too short: a leader may wait that
// long before it tries again to reach a node that was away.
const (
	Patience        = 30 * time.Second
	electionTimeout = Patience
)

// Member is a node of a Cluster. Its addresses and its data directory survive a restart.
type Member struct {
	*node.Node
	ID  string
	Dir string
	// Asked counts how often the others have asked it who it is.
	Asked atomic.Int64
}

// Cluster is a cluster whose nodes can be stopped and started one by one.
type Cluster struct {
	T         *testing.T
	Allowed   []string // what the test does not hold to the OpenAPI document
	RaftPeers map[string]string
	HTTPPeers map[string]string
	Nodes     []*Member
}

// NewCluster returns a cluster of three that do not run yet.
func NewCluster(t *testing.T) *Cluster {
	t.Helper()
	c := &Cluster{T: t, RaftPeers: map[string]string{}, HTTPPeers: map[string]string{}}
	addresses := node.Addresses(t, len(nodeIDs))
	for i, id := range nodeIDs {
		n := c.NewMember(id)
		c.RaftPeers[id], c.HTTPPeers[id] = addresses[i], n.URL()
		c.Nodes = append(c.Nodes, n)
	}
	t.Cleanup(func() { node.End(c.Nodes[0].Node, c.Nodes[1].Node, c.Nodes[2].Node) })
	return c
}

// NewMember returns a node that does not run yet.
func (c *Cluster) NewMember(id string) *Member {
	c.T.Helper()
	m := &Member{ID: id, Dir: filepath.Join(c.T.TempDir(), "store")}
	m.Node = node.Configured(c.T, node.Basic(m.Dir))
	m.WhileDown(node.Unavailable)
	m.Meddle(nil)
	return m
}

// Meddle puts a middleware before the node, and goes on counting who asks.
func (m *Member) Meddle(with node.Middleware) {
	m.Node.Meddle(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.URL.Path == "/version" && r.Header.Get("Authorization") == "" {
			m.Asked.Add(1)
		}
		if with != nil {
			with(w, r, next)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Config returns the settings of a node.
func (c *Cluster) Config(n *Member) *node.Settings {
	settings := node.Basic(n.Dir)
	settings.ResultWebhookMaxAttempts = 1
	settings.Raft = node.RaftSettings{
		Enabled: true, SelfID: n.ID, BindAddr: c.RaftPeers[n.ID], Bootstrap: n == c.Nodes[0], Peers: c.RaftPeers, PeerHTTPAddrs: c.HTTPPeers,
		MuxEnabled: true, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	SteadyTimeouts(&settings.Raft)
	return settings
}

// TryStart starts a node, after change has edited its settings. The error is that of a node
// that refuses to start.
func (c *Cluster) TryStart(n *Member, change func(*node.Settings)) error {
	c.T.Helper()
	settings := c.Config(n)
	if change != nil {
		change(settings)
	}
	n.Settings = settings
	n.Allow(c.Allowed...)
	return n.Begin()
}

// Start starts a node, after change has edited its settings.
func (c *Cluster) Start(n *Member, change func(*node.Settings)) {
	c.T.Helper()
	if err := c.TryStart(n, change); err != nil {
		c.T.Fatalf("%s: %v", n.ID, err)
	}
}

// Restart stops a node and starts it again on its directory.
func (c *Cluster) Restart(n *Member, change func(*node.Settings)) {
	c.T.Helper()
	n.Stop()
	c.Start(n, change)
}

// Stop shuts the node down, if it runs.
func (m *Member) Stop() {
	if m.Running() {
		m.Halt()
	}
}

// WaitWrites waits until some node of the cluster acknowledges a create, through whichever
// node leads.
func (c *Cluster) WaitWrites() {
	c.T.Helper()
	wait.Until(c.T, electionTimeout, "the cluster to accept a write", func() bool {
		return c.Nodes[0].Call(http.MethodPost, "/tasks", `{"command":"GENERATE_MASTER","payload":{"n":1}}`, nil) == http.StatusAccepted
	})
}

// WaitFormed waits until every node holds the record of the cluster and knows the members of
// every group. It returns the ID of the cluster, which all of them name.
func (c *Cluster) WaitFormed() string {
	c.T.Helper()
	wait.Until(c.T, electionTimeout, "every node to hold the record of the cluster", func() bool {
		return !slices.ContainsFunc(c.Nodes, func(n *Member) bool { return !n.Report().Formed || !n.KnowsMembers() })
	})
	id := c.Nodes[0].Report().ClusterID
	for _, n := range c.Nodes {
		if r := n.Report(); r.ClusterID != id || id == "" {
			c.T.Fatalf("%s belongs to cluster %q and %s to %q", c.Nodes[0].ID, id, n.ID, r.ClusterID)
		}
	}
	return id
}

// Leader returns the running node that leads a shard, as soon as there is one.
func (c *Cluster) Leader(shard int) *Member {
	c.T.Helper()
	var leader *Member
	wait.Until(c.T, electionTimeout, "a leader", func() bool {
		for _, n := range c.Nodes {
			if n.Running() && n.Leads(shard) {
				leader = n
				return true
			}
		}
		return false
	})
	return leader
}

// Voter is a node of a cluster that is not told where the others have their HTTP API: who asks
// has to find the leader.
type Voter struct {
	*node.Node
	ID       string
	BindAddr string
	Closed   atomic.Bool
}

// Shutdown ends the node.
func (v *Voter) Shutdown() error {
	if !v.Closed.Swap(true) {
		v.Unplug()
		v.Halt()
	}
	return nil
}

// StartVoterAt starts one node over the store at path, which may be the store of a node that
// was shut down. raft, when given, changes its Raft settings.
func StartVoterAt(t *testing.T, path, id string, peers map[string]string, bootstrap, fsync bool, raft ...func(*node.RaftSettings)) *Voter {
	t.Helper()
	settings := node.Basic(path)
	settings.ProducerAuthConfig = json.RawMessage(`{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","eventTypes":["cf-logs"],"raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`)
	settings.PersistenceConfig = Storage(path, 1, fsync)
	settings.Raft = node.RaftSettings{
		Enabled: true, SelfID: id, BindAddr: peers[id], Bootstrap: bootstrap, Peers: peers, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	SteadyTimeouts(&settings.Raft)
	for _, change := range raft {
		change(&settings.Raft)
	}
	return &Voter{Node: Launched(t, settings), ID: id, BindAddr: peers[id]}
}

// Peers returns a place for the Raft port of each of three nodes, by its name.
func Peers(t *testing.T) map[string]string {
	t.Helper()
	peers := map[string]string{}
	for i, address := range node.Addresses(t, len(nodeIDs)) {
		peers[nodeIDs[i]] = address
	}
	return peers
}

// Restart starts a node again that was closed.
func (n *TrioNode) Restart() {
	n.Start()
	n.closed.Store(false)
}

// Scatter has two nodes lead the shards between them and returns both. No request moves the
// leader of one shard, and the shards elect theirs one by one: it ends the node that leads
// all of them until the elections come out that way. That node is left stopped. Before each time
// it calls before with the two that go on: they can bring the leaders together again at any
// time from then on.
func (c *Trio) Scatter(first int, before ...func(others []int)) (left []int) {
	c.T.Helper()
	for range 20 {
		for _, call := range before {
			call(c.Others(first))
		}
		left, leads := c.StopLeaderOfAll(first)
		if leads[left[0]] > 0 && leads[left[1]] > 0 {
			return left
		}
		c.Nodes[first].Restart()
		if c.Nodes[first].Settings.Raft.PeerHTTPAddrs == nil {
			first = c.WaitLeaderOfAll(electionTimeout) // no node can ask another one whether it could take the lead
			continue
		}
		// The node that comes back lacks what it has missed, and would lose every election to
		// the other one. The lead goes to it only when it has everything.
		c.Transfer(left[0], first)
	}
	c.T.Fatal("one node wins every election")
	return nil
}

// Transfer has the operator make a node the leader of every shard. It asks again while that
// node is not ready for it.
func (c *Trio) Transfer(from, to int) {
	c.T.Helper()
	wait.Until(c.T, electionTimeout, c.Nodes[to].ID+" to get every shard", func() bool {
		return c.Call(from, http.MethodPost, "/v1/codeq/admin/cluster/transfer", "dev-token", map[string]any{"to": c.Nodes[to].ID}, nil).Status == http.StatusOK
	})
	c.WaitTogether(to)
}

// Total sums a counter over its series with these labels and over all running nodes.
func (c *Trio) Total(name string, labels map[string]string) (total float64) {
	for i, n := range c.Nodes {
		if c.Running(i) {
			total += n.Metrics(name).Total(name, labels)
		}
	}
	return total
}

// Launched starts a server that may not get ready before the others of its cluster run.
func Launched(t *testing.T, settings *node.Settings) *node.Node {
	t.Helper()
	n := node.Configured(t, settings)
	if err := n.Begin(); err != nil {
		t.Fatal(err)
	}
	return n
}

// PathOf returns the data directory in the settings of a server.
func PathOf(t *testing.T, settings *node.Settings) string {
	t.Helper()
	var persistence struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(settings.PersistenceConfig, &persistence); err != nil {
		t.Fatal(err)
	}
	return persistence.Path
}
