package leader

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// raftScrape is one scrape of a node that runs Raft.
type raftScrape struct{ metric.Samples }

func scrapeRaft(t *testing.T, n *suite.Member) raftScrape {
	t.Helper()
	return raftScrape{metric.Scrape(t, n.URL(), "codeq_raft_is_leader", "codeq_raft_peers", "codeq_raft_term", "codeq_raft_commit_index",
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

// scrapeLeader waits until a node leads the shard and returns it with its first
// scrape since. A scrape during which the node lost the lead does not count.
func scrapeLeader(c *suite.Cluster, shard int) (*suite.Member, raftScrape) {
	c.T.Helper()
	var leader *suite.Member
	var got raftScrape
	wait.Until(c.T, 20*time.Second, fmt.Sprintf("a leader of shard %d", shard), func() bool {
		for _, n := range c.Running() {
			group := n.Groups()[shard]
			if !group.IsLeader() {
				continue
			}
			leader, got = n, scrapeRaft(c.T, n)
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
func waitCaughtUp(c *suite.Cluster, shards int) {
	c.T.Helper()
	wait.Until(c.T, 20*time.Second, "every node to follow the leader of every shard", func() bool {
		for shard := range shards {
			leaders, commits := 0.0, map[float64]bool{}
			for _, n := range c.Running() {
				got := scrapeRaft(c.T, n)
				leaders += got.raft(c.T, "is_leader", shard)
				commits[got.raft(c.T, "commit_index", shard)] = true
				if got.raft(c.T, "peers", shard) != 3 || got.raft(c.T, "applied_index", shard) != got.raft(c.T, "commit_index", shard) {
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

// Each node reports its own Raft groups, although three
// nodes make the cluster. A new leader is in the first scrape after its
// election, and a node that comes back reports where it stands.
func TestRaftMetricsFollowTheLeadersOfTwoShards(t *testing.T) {
	node.Parallel(t)
	const shards = 2
	c := suite.NewCluster(t)
	for _, n := range slices.Backward(c.Nodes) { // the node that bootstraps goes last
		c.Start(n, suite.WithShards(t, shards))
	}
	c.WaitWrites()
	waitCaughtUp(c, shards)

	old, before := scrapeLeader(c, 0)
	if before.raft(t, "is_leader", 0) != 1 || before.raft(t, "last_contact_seconds", 0) != 0 {
		t.Fatalf("the leader reports is_leader %v and last_contact_seconds %v", before.raft(t, "is_leader", 0), before.raft(t, "last_contact_seconds", 0))
	}
	for _, n := range c.Running() {
		if got := scrapeRaft(t, n); n != old && (got.raft(t, "is_leader", 0) != 0 || got.raft(t, "last_contact_seconds", 0) <= 0) {
			t.Fatalf("%s follows and reports is_leader %v and last_contact_seconds %v", n.ID, got.raft(t, "is_leader", 0), got.raft(t, "last_contact_seconds", 0))
		}
	}
	if _, reported := before.Samples[`codeq_raft_last_snapshot_age_seconds{shard="0"}`]; reported {
		t.Fatal("a cluster without a snapshot reports the age of one")
	}

	old.Stop()
	leader, after := scrapeLeader(c, 0)
	if after.raft(t, "is_leader", 0) != 1 || after.raft(t, "term", 0) <= before.raft(t, "term", 0) {
		t.Fatalf("the first scrape of the new leader %s: is_leader %v, term %v; the term before was %v",
			leader.ID, after.raft(t, "is_leader", 0), after.raft(t, "term", 0), before.raft(t, "term", 0))
	}

	c.Start(old, suite.WithShards(t, shards))
	waitCaughtUp(c, shards)
	if back := scrapeRaft(t, old); back.raft(t, "term", 0) < after.raft(t, "term", 0) || back.raft(t, "commit_index", 0) < before.raft(t, "commit_index", 0) {
		t.Fatalf("the restarted node reports term %v and commit_index %v; they were %v and %v",
			back.raft(t, "term", 0), back.raft(t, "commit_index", 0), after.raft(t, "term", 0), before.raft(t, "commit_index", 0))
	}
}

// What the process counts about Raft has no shard, and is there all the same.
func TestNoRaftMetricsWithoutRaft(t *testing.T) {
	node.Parallel(t)
	s := suite.New(t)
	got := metric.Scrape(t, s.Base)
	if len(got) == 0 {
		t.Fatal("the scrape is empty")
	}
	for series := range got {
		if strings.HasPrefix(series, "codeq_raft_") && strings.Contains(series, `shard="`) {
			t.Errorf("a server without Raft reports %s", series)
		}
	}
}
