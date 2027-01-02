package suite

import (
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/chaos"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// RaftLinks are the Raft connections of a cluster, each through a proxy:
// raftLinks[a][b] carries the requests of node a to node b and their answers. With
// them a test moves the leadership while every node runs on.
type RaftLinks map[string]map[string]*chaos.Proxy

// Join makes a node reach its peers through the proxies.
func (l RaftLinks) Join(t *testing.T, cfg *node.RaftSettings) {
	t.Helper()
	l[cfg.SelfID] = map[string]*chaos.Proxy{}
	cfg.PeerDialAddrs = map[string]string{}
	for peer, addr := range cfg.Peers {
		if peer == cfg.SelfID {
			continue
		}
		proxy, err := chaos.NewProxy(addr)
		if err != nil {
			t.Fatalf("proxy from %s to %s: %v", cfg.SelfID, peer, err)
		}
		t.Cleanup(func() { _ = proxy.Close() })
		l[cfg.SelfID][peer], cfg.PeerDialAddrs[peer] = proxy, proxy.Addr()
	}
}

// Lead makes a node the leader of all groups. While the requests of the other nodes
// go nowhere, the one that leads loses its lease, and only this node can win an
// election. It cannot either if it lacks an entry that they have. Then it catches up
// with the links healed, and tries again.
func (l RaftLinks) Lead(c *Trio, node int) {
	c.T.Helper()
	groups := c.Nodes[node].Groups()
	for range 10 {
		l.Each(func(from string, link *chaos.Proxy) {
			if from != c.Nodes[node].ID {
				link.Block(0)
				link.Block(1)
			}
		})
		wait.Poll(5*time.Second, func() bool {
			for _, group := range groups {
				if !group.IsLeader() {
					return false
				}
			}
			return true
		})
		l.Each(func(_ string, link *chaos.Proxy) { link.Heal() })
		if c.WaitLeaderOfAll(20*time.Second) == node {
			return
		}
	}
	c.T.Fatalf("%s does not become the leader", c.Nodes[node].ID)
}

// Each calls do for the link from every node to every other one.
func (l RaftLinks) Each(do func(from string, link *chaos.Proxy)) {
	for from, links := range l {
		for _, link := range links {
			do(from, link)
		}
	}
}
