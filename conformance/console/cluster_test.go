//go:build browser

package console

import (
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// TestConsoleOfACluster opens the console on a node that leads nothing. The answer
// about the members comes from the leader then, and the one about the build from the
// node itself.
func TestConsoleOfACluster(t *testing.T) {
	t.Parallel()
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 2, HTTPPeers: true, Base: func(t *testing.T) *node.Settings {
		t.Helper()
		settings := suite.OneOperator(t)
		settings.Console.Enabled = true
		return settings
	}})
	c.WaitFormed()
	first := c.WaitLeaderOfAll(30 * time.Second)
	others := c.Others(first)
	leader, asked, away := c.Nodes[first], c.Nodes[others[0]], c.Nodes[others[1]]
	page := startChrome(t).page(t)
	page.open(asked.URL() + "/console/")
	page.fill("Bearer token", asked.Token)
	page.click("button", "Sign in")
	page.click("nav a", "Cluster")
	page.shows("Healthy")
	page.shows("All 3 nodes answer, and " + leader.ID + " leads every shard. The cluster goes on when one of them is lost.")
	page.shows("2 of 2 shards")
	page.shows("The node that has answered")
	var answered string
	page.eval("[...document.querySelectorAll('.facts dt')].find((name) => name.textContent === 'Node').nextSibling.textContent", &answered)
	if answered != asked.ID {
		t.Errorf("the page says that %q has answered; want %s, which serves it", answered, asked.ID)
	}

	away.Close()
	page.shows("A node is away")
	page.shows(away.ID + " does not answer. The cluster stops when one more is lost.")
	page.shows("Problems")
	if complaints := page.complaints(); len(complaints) > 0 {
		t.Errorf("the browser complained: %q", complaints)
	}
}
