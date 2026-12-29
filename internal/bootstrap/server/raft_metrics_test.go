package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// raftScrape is one scrape of a node that runs Raft.
type raftScrape struct{ metric.Samples }

func scrapeRaft(t *testing.T, n *versionNode) raftScrape {
	t.Helper()
	return raftScrape{metric.Scrape(t, n.server.URL, "codeq_raft_is_leader", "codeq_raft_peers", "codeq_raft_term", "codeq_raft_commit_index",
		"codeq_raft_applied_index", "codeq_raft_last_contact_seconds", "codeq_raft_last_snapshot_age_seconds")}
}

// raft returns a Raft metric of one shard and fails the test when the scrape
// does not have it.
func (s raftScrape) raft(t *testing.T, name string, shard int) float64 {
	t.Helper()
	series := fmt.Sprintf("codeq_raft_%s{shard=%q}", name, strconv.Itoa(shard))
	value, ok := s.Samples[series]
	if !ok {
		t.Fatalf("the scrape has no %s", series)
	}
	return value
}

// withShards sets the number of shards of a node.
func withShards(t *testing.T, n int) func(*config.Config) {
	t.Helper()
	return func(cfg *config.Config) {
		cfg.PersistenceConfig, _ = json.Marshal(map[string]any{topicPersistencePathKey: persistencePath(t, cfg), fwdNumShards: n})
	}
}

// running lists the nodes that are up.
func (c *versionCluster) running() []*versionNode {
	return slices.DeleteFunc(slices.Clone(c.nodes), func(n *versionNode) bool { return n.app == nil })
}

// scrapeLeader waits until a node leads the shard and returns it with its first
// scrape since. A scrape during which the node lost the lead does not count.
func (c *versionCluster) scrapeLeader(shard int) (*versionNode, raftScrape) {
	c.t.Helper()
	var leader *versionNode
	var got raftScrape
	wait.Until(c.t, 20*time.Second, fmt.Sprintf("a leader of shard %d", shard), func() bool {
		for _, n := range c.running() {
			group := n.app.RaftGroups[shard]
			if !group.IsLeader() {
				continue
			}
			leader, got = n, scrapeRaft(c.t, n)
			if group.IsLeader() {
				return true
			}
		}
		return false
	})
	return leader, got
}

// waitCaughtUp waits until every running node reports each shard with one
// leader in the whole cluster, all members, and nothing left to apply.
func (c *versionCluster) waitCaughtUp(shards int) {
	c.t.Helper()
	wait.Until(c.t, 20*time.Second, "every node to follow the leader of every shard", func() bool {
		for shard := range shards {
			leaders, commits := 0.0, map[float64]bool{}
			for _, n := range c.running() {
				got := scrapeRaft(c.t, n)
				leaders += got.raft(c.t, "is_leader", shard)
				commits[got.raft(c.t, "commit_index", shard)] = true
				if got.raft(c.t, "peers", shard) != 3 || got.raft(c.t, "applied_index", shard) != got.raft(c.t, "commit_index", shard) {
					return false
				}
			}
			if leaders != 1 || len(commits) != 1 {
				return false
			}
		}
		return true
	})
}

// Each node reports its own Raft groups, although the three nodes of this
// cluster share a process. A new leader is in the first scrape after its
// election, and a node that comes back reports where it stands.
func TestRaftMetricsFollowTheLeadersOfTwoShards(t *testing.T) {
	parallelCluster(t)
	const shards = 2
	c := newVersionCluster(t)
	for _, n := range slices.Backward(c.nodes) { // the node that bootstraps goes last
		c.start(n, current, withShards(t, shards))
	}
	c.waitWrites()
	c.waitCaughtUp(shards)

	old, before := c.scrapeLeader(0)
	if before.raft(t, "is_leader", 0) != 1 || before.raft(t, "last_contact_seconds", 0) != 0 {
		t.Fatalf("the leader reports is_leader %v and last_contact_seconds %v", before.raft(t, "is_leader", 0), before.raft(t, "last_contact_seconds", 0))
	}
	for _, n := range c.running() {
		if got := scrapeRaft(t, n); n != old && (got.raft(t, "is_leader", 0) != 0 || got.raft(t, "last_contact_seconds", 0) <= 0) {
			t.Fatalf("%s follows and reports is_leader %v and last_contact_seconds %v", n.id, got.raft(t, "is_leader", 0), got.raft(t, "last_contact_seconds", 0))
		}
	}
	if _, reported := before.Samples[`codeq_raft_last_snapshot_age_seconds{shard="0"}`]; reported {
		t.Fatal("a cluster without a snapshot reports the age of one")
	}

	old.stop()
	leader, after := c.scrapeLeader(0)
	if after.raft(t, "is_leader", 0) != 1 || after.raft(t, "term", 0) <= before.raft(t, "term", 0) {
		t.Fatalf("the first scrape of the new leader %s: is_leader %v, term %v; the term before was %v",
			leader.id, after.raft(t, "is_leader", 0), after.raft(t, "term", 0), before.raft(t, "term", 0))
	}

	c.start(old, current, withShards(t, shards))
	c.waitCaughtUp(shards)
	if back := scrapeRaft(t, old); back.raft(t, "term", 0) < after.raft(t, "term", 0) || back.raft(t, "commit_index", 0) < before.raft(t, "commit_index", 0) {
		t.Fatalf("the restarted node reports term %v and commit_index %v; they were %v and %v",
			back.raft(t, "term", 0), back.raft(t, "commit_index", 0), after.raft(t, "term", 0), before.raft(t, "commit_index", 0))
	}
}

// What the process counts about Raft has no shard, and is there when another test of
// this process has used Raft. The handovers are counted for each shard, so the counts of
// those tests have to go first.
func TestNoRaftMetricsWithoutRaft(t *testing.T) {
	metrics.RaftHandovers.Reset()
	s := newBindingSuite(t)
	got := metric.Scrape(t, s.base)
	if len(got) == 0 {
		t.Fatal("the scrape is empty")
	}
	for series := range got {
		if strings.HasPrefix(series, "codeq_raft_") && strings.Contains(series, `shard="`) {
			t.Errorf("a server without Raft reports %s", series)
		}
	}
}
