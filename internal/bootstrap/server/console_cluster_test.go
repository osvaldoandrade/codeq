//go:build browser

package server

import (
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// TestConsoleOfACluster opens the console on a node that leads nothing. The answer
// about the members comes from the leader then, and the one about the build from the
// node itself.
func TestConsoleOfACluster(t *testing.T) {
	c := newMemberCluster(t, 2, func(cfg *config.Config) { cfg.Console.Enabled = true })
	leader := c.leadsAll(c.nodes[0])
	page := startChrome(t).page(t)
	page.open(c.nodes[1].server.URL + "/console/")
	page.fill("Bearer token", fwdToken)
	page.click("button", "Sign in")
	page.click("nav a", "Cluster")
	page.shows("Healthy")
	page.shows("All 3 nodes answer, and " + leader.id + " leads every shard. The cluster goes on when one of them is lost.")
	page.shows("2 of 2 shards")
	page.shows("The node that has answered")
	var node string
	page.eval("[...document.querySelectorAll('.facts dt')].find((name) => name.textContent === 'Node').nextSibling.textContent", &node)
	if node != c.nodes[1].id {
		t.Errorf("the page says that %q has answered; want %s, which serves it", node, c.nodes[1].id)
	}

	c.nodes[2].stop()
	page.shows("A node is away")
	page.shows(c.nodes[2].id + " does not answer. The cluster stops when one more is lost.")
	page.shows("Problems")
	if complaints := page.complaints(); len(complaints) > 0 {
		t.Errorf("the browser complained: %q", complaints)
	}
}
