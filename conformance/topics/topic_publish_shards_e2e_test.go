package topics

import (
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// Several shards have a leader each. Whoever publishes needs the lead of all shards
// that get a task, so a publish works while one node leads them, and is refused as a
// whole while two nodes share them.
func TestPublishWithSeveralLeaders(t *testing.T) {
	node.Parallel(t)
	// The hash that spreads the tasks never puts the ones for billing and search on
	// the same of two shards, whatever the message is called.
	together := false // two leaders stay two
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 2, HTTPPeers: true, Base: suite.OneOperator, Raft: func(cfg *node.RaftSettings) {
		cfg.KeepLeadersTogether = &together
	}})
	c.WaitFormed()
	first := c.WaitLeaderOfAll(suite.WakeupTimeout)
	subscribeOn(c, first, "billing", fanSearch)
	order := map[string]any{"messageId": "order-1"}
	for node := range c.Nodes {
		publishOn(c, node, order, "billing", fanSearch)
	}

	left := c.Scatter(first)
	for i, n := range c.Nodes {
		if !c.Running(i) {
			n.Restart()
		}
	}
	c.WaitFormed()
	for node := range c.Nodes {
		for _, fields := range []map[string]any{order, {"messageId": "order-2"}, nil} {
			r := c.Call(node, http.MethodPost, suite.PublishPath("orders"), "dev-token", message(fields), nil)
			c.Expect(r, http.StatusServiceUnavailable, "leader_unavailable", "publish while two nodes share the shards")
		}
	}
	for _, name := range []string{"billing", fanSearch} {
		if r := c.Call(left[0], http.MethodGet, "/v1/codeq/tasks/order-2:"+name, "dev-token", nil, nil); r.Status != http.StatusNotFound {
			t.Fatalf("a refused publish left a task: %d %s", r.Status, r.Raw)
		}
	}

	c.Transfer(left[0], left[1])
	for node := range c.Nodes {
		publishOn(c, node, order, "billing", fanSearch)
		publishOn(c, node, map[string]any{"messageId": "order-2"}, "billing", fanSearch)
	}
}
