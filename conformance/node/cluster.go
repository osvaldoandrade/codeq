package node

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/chaos"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// electionTimeout is how long a cluster of a test may take to agree on its leaders.
const electionTimeout = 30 * time.Second

// Cluster is a cluster of servers that replicate their stores with Raft. Each of them is a
// process, and can be stopped, killed and started again. The network between them can break.
type Cluster struct {
	Nodes []*Node

	tb    testing.TB
	links map[string]map[string]*chaos.Proxy // who dials, and whom
}

// Basic returns settings with one token for everything, and nothing but the store at path.
func Basic(path string) *Settings {
	persistence, _ := json.Marshal(map[string]any{"path": path, "numShards": 1})
	return &Settings{
		Timezone: "UTC", LogLevel: "error", LogFormat: "json", Env: "dev",
		DefaultLeaseSeconds: 60, RequeueInspectLimit: 50, MaxAttemptsDefault: 5,
		BackoffPolicy: "fixed", BackoffBaseSeconds: 1, BackoffMaxSeconds: 3,
		WebhookHmacSecret: "secret", WorkerAudience: "codeq-worker",
		ResultWebhookMaxAttempts: 3, ResultWebhookBaseBackoffSeconds: 1, ResultWebhookMaxBackoffSeconds: 2,
		ProducerAuthProvider: static,
		ProducerAuthConfig:   json.RawMessage(`{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`),
		WorkerAuthProvider:   static,
		WorkerAuthConfig:     json.RawMessage(`{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`),
		PersistenceProvider:  "pebble", PersistenceConfig: persistence,
	}
}

// NewCluster returns the nodes of a cluster of this size, which do not run yet. They are
// called node-1, node-2 and so on, and the first one is to form the cluster. The changes are
// made to the settings of each of them.
func NewCluster(tb testing.TB, size int, change ...func(*Settings)) *Cluster {
	tb.Helper()
	c := &Cluster{tb: tb, links: map[string]map[string]*chaos.Proxy{}}
	raft, calls := map[string]string{}, map[string]string{}
	for i, address := range Addresses(tb, size) {
		id := fmt.Sprintf("node-%d", i+1)
		n := Configured(tb, Basic(filepath.Join(tb.TempDir(), "store")))
		n.Settings.Raft = RaftSettings{
			Enabled: true, SelfID: id, BindAddr: address, Bootstrap: i == 0, MuxEnabled: true, CommitMS: 10, ApplyTimeoutSeconds: 3,
			// As long as by default. Shorter ones do not pay on a busy machine, where votes are late.
			HeartbeatMS: 1000, ElectionMS: 1000, LeaderLeaseMS: 1000,
		}
		raft[id], calls[id] = address, n.URL()
		c.Nodes = append(c.Nodes, n)
	}
	for _, n := range c.Nodes {
		n.Settings.Raft.Peers, n.Settings.Raft.PeerHTTPAddrs = raft, calls
		c.link(n)
		for _, apply := range change {
			apply(n.Settings)
		}
	}
	// Before the links: a node that stops says so to the others.
	tb.Cleanup(func() { End(c.Nodes...) })
	return c
}

// link makes a node reach the others through proxies.
func (c *Cluster) link(n *Node) {
	c.tb.Helper()
	raft := &n.Settings.Raft
	raft.PeerDialAddrs = map[string]string{}
	c.links[raft.SelfID] = map[string]*chaos.Proxy{}
	for peer, address := range raft.Peers {
		if peer == raft.SelfID {
			continue
		}
		proxy, err := chaos.NewProxy(address)
		if err != nil {
			c.tb.Fatal(err)
		}
		c.tb.Cleanup(func() { _ = proxy.Close() })
		c.links[raft.SelfID][peer], raft.PeerDialAddrs[peer] = proxy, proxy.Addr()
	}
}

// Start runs every node and waits until each of them is ready. The one that forms the cluster
// comes last, so that the others listen already.
func (c *Cluster) Start() {
	c.tb.Helper()
	for i := range c.Nodes {
		if err := c.Nodes[(i+1)%len(c.Nodes)].Begin(); err != nil {
			c.tb.Fatal(err)
		}
	}
	c.Agree()
}

// Agree waits until the nodes that run are ready and name the same leader for each shard.
func (c *Cluster) Agree() {
	c.tb.Helper()
	wait.Until(c.tb, electionTimeout, "the nodes to agree on their leaders", func() bool {
		var all []string
		for _, n := range c.Nodes {
			if !n.Running() {
				continue
			}
			leaders := n.leaders()
			if leaders == nil || all != nil && !slices.Equal(leaders, all) {
				return false
			}
			all = leaders
		}
		return all != nil
	})
}

// leaders returns the leader of each shard as a node knows it, or nil while it is not ready or
// misses one.
func (n *Node) leaders() (leaders []string) {
	n.tb.Helper()
	for _, group := range n.Status().Groups {
		if !group.HasLeader {
			return nil
		}
		leaders = append(leaders, group.LeaderID)
	}
	if !n.Ready() {
		return nil
	}
	return leaders
}

// Leader returns the node that leads a shard, as soon as there is one.
func (c *Cluster) Leader(shard int) *Node {
	c.tb.Helper()
	var leader *Node
	wait.Until(c.tb, electionTimeout, fmt.Sprintf("a leader of shard %d", shard), func() bool {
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

// Leads reports whether the node says that it leads a shard.
func (n *Node) Leads(shard int) bool {
	groups := n.Status().Groups
	return shard < len(groups) && groups[shard].IsLeader
}

// KnowsMembers reports whether the node knows who votes in each of its groups. The leader of a
// new group is elected before the others know that, and without it they cannot elect another one:
// a test that ends the first leader has to wait for it.
func (n *Node) KnowsMembers() bool {
	n.tb.Helper()
	const peers = "codeq_raft_peers"
	groups := n.Status().Groups
	known := n.Metrics(peers)
	return len(groups) > 0 && !slices.ContainsFunc(groups, func(g Standing) bool {
		return known.Total(peers, map[string]string{"shard": strconv.Itoa(g.ShardIdx)}) == 0
	})
}

// Others returns the nodes that run, but for one.
func (c *Cluster) Others(but *Node) (others []*Node) {
	for _, n := range c.Nodes {
		if n != but && n.Running() {
			others = append(others, n)
		}
	}
	return others
}

// Cut separates a node from the others: nothing that Raft sends arrives, in either direction.
// The HTTP APIs still reach each other.
func (c *Cluster) Cut(n *Node) {
	c.each(n, func(link *chaos.Proxy) {
		link.Block(chaos.Up)
		link.Block(chaos.Down)
	})
}

// Heal undoes Cut.
func (c *Cluster) Heal(n *Node) { c.each(n, (*chaos.Proxy).Heal) }

func (c *Cluster) each(n *Node, do func(link *chaos.Proxy)) {
	id := n.Settings.Raft.SelfID
	for from, links := range c.links {
		for to, link := range links {
			if from == id || to == id {
				do(link)
			}
		}
	}
}

// Call is Node.Call for a request that the cluster has to answer with a status at some point:
// it is sent again as long as there is no leader for it.
func (c *Cluster) Call(n *Node, method, path, body string, want int, v any) {
	c.tb.Helper()
	var status int
	if !wait.Poll(electionTimeout, func() bool {
		status = n.Call(method, path, body, v)
		return status != http.StatusServiceUnavailable
	}) || status != want {
		c.tb.Fatalf("%s %s: %d, want %d", method, path, status, want)
	}
}
