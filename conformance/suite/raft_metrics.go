package suite

import (
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

// WithShards sets the number of shards of a node.
func WithShards(t *testing.T, n int) func(*node.Settings) {
	t.Helper()
	return func(cfg *node.Settings) {
		cfg.Persist("numShards", n)
	}
}

// Running lists the nodes that are up.
func (c *Cluster) Running() []*Member {
	return slices.DeleteFunc(slices.Clone(c.Nodes), func(n *Member) bool { return !n.Node.Running() })
}
