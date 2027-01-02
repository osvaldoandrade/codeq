package leader

import (
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const handoversMetric = "codeq_raft_handovers_total"

// handovers returns how many handovers of any shard had an outcome.
func handovers(c *suite.Trio, outcome string) float64 {
	return c.Total(handoversMetric, map[string]string{"outcome": outcome})
}

func TestANodeHandsAllItsShardsOverAtOnce(t *testing.T) {
	node.Parallel(t)
	const shards = 4
	c := suite.StartTrio(t, suite.TrioOptions{Shards: shards, HTTPPeers: true, Base: suite.OneOperator})
	leader := c.WaitLeaderOfAll(30 * time.Second)
	// The node that stops hands them over, and then serves until load balancers have noticed.
	stops := c.Nodes[leader]
	stops.Send(syscall.SIGTERM)
	wait.Until(t, suite.Patience, "another node to lead every shard", func() bool {
		leads, known := c.Settled()
		return known && leads[leader] == 0 && slices.Contains(leads, shards)
	})
	wait.Until(t, suite.Patience, "the metric to count a handover of every shard", func() bool { return handovers(c, "moved") == shards })
	stops.WaitLeft()
}
