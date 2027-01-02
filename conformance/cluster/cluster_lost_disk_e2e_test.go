package cluster

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// loseDisk starts a node that is stopped again, with an empty data directory. It
// waits to be added and has every other setting it had.
func (c *memberCluster) loseDisk(n *suite.Member, join ...string) {
	c.T.Helper()
	if err := os.RemoveAll(n.Dir); err != nil {
		c.T.Fatal(err)
	}
	c.Start(n, c.configured(n, func(cfg *node.Settings) { cfg.Raft.Bootstrap, cfg.Raft.Join = false, join }))
}

// A task counts as soon as two of three nodes have it. node-3 is one of the two
// and loses its disk, while node-2, which was down, comes back. A cluster of the
// two has no leader: it would be without the task. node-3 is a node that is down
// for the others, whatever they send it, until it was removed and added. It needs
// no restart and no other directory for that.
func TestANodeThatLostItsDiskIsDownUntilItIsAdded(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	c.leadsAll(one)
	two.Stop()
	var tasks []string
	for range 10 {
		tasks = append(tasks, c.createTask())
	}
	three.Stop()
	one.Stop()

	c.loseDisk(three, one.URL())
	c.Start(two, c.configured(two, nil))
	if wait.Poll(5*time.Second, func() bool { return leads(two) || leads(three) }) { // the timeout for an election is one second
		t.Fatal("a node without the tasks leads a group")
	}
	expectNoMember(t, three, "not-added", notAdded, "if it was a member before, it has to be removed first")

	c.Start(one, c.configured(one, nil))
	c.waitHeld([]*suite.Member{one, two}, c.Nodes)
	expectTasks := func(on *suite.Member) {
		t.Helper()
		for _, id := range tasks {
			if status, answer := suite.DoJSON(t, t.Context(), http.MethodGet, on.URL()+"/v1/codeq/tasks/"+id, "dev-token", nil, nil); status != http.StatusOK {
				t.Errorf("a task that was acknowledged, on %s: %d %s", on.ID, status, answer)
			}
		}
	}
	expectTasks(one)
	expectTasks(two)
	if status, answer := c.operate(one, http.MethodPost, "/v1/codeq/admin/cluster/transfer", map[string]string{"to": three.ID}, nil); status == http.StatusOK {
		t.Errorf("the leadership goes to a node without data: %s", answer)
	}
	if status, answer := c.operate(one, http.MethodPost, "/v1/codeq/admin/cluster/members", memberOf(three), nil); status != http.StatusConflict || !strings.Contains(answer, "remove node-3 first") {
		t.Fatalf("a voter without its data is added: %d %s", status, answer)
	}
	for i, at := range c.view(three).Groups {
		if at.LastIndex != 0 || at.Term != 0 {
			t.Errorf("the node that waits takes part in group %d: %+v", i, at)
		}
	}

	c.remove(one, three.ID)
	c.add(one, three)
	suite.WaitReadiness(t, three.URL(), "/readyz", http.StatusOK, allWell)
	c.expectMembers(one, one, two, three)
	expectTasks(three)
}
