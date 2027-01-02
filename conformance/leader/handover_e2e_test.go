package leader

import (
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// handovers returns how many handovers of any shard had an outcome.
func handovers(c *suite.Trio, outcome string) float64 {
	return c.Total("codeq_raft_handovers_total", map[string]string{"outcome": outcome})
}

func TestANodeHandsAllItsShardsOverAtOnce(t *testing.T) {
	node.Parallel(t)
	const shards = 4
	c := suite.StartTrio(t, suite.TrioOptions{Shards: shards, HTTPPeers: true, Base: suite.OneOperator})
	leader := c.WaitLeaderOfAll(20 * time.Second)
	next := c.Others(leader)[0]
	before := handovers(c, "moved")
	c.Transfer(leader, next)
	if n := handovers(c, "moved") - before; n != shards {
		t.Errorf("the metric has counted %v handovers, want %d", n, shards)
	}
}
