package server

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// loseDisk starts a node that is stopped again, with an empty data directory. It
// waits to be added and has every other setting it had.
func (c *memberCluster) loseDisk(n *versionNode, join ...string) {
	c.t.Helper()
	if err := os.RemoveAll(n.dir); err != nil {
		c.t.Fatal(err)
	}
	c.start(n, current, c.configured(n, func(cfg *config.Config) { cfg.Raft.Bootstrap, cfg.Raft.Join = false, join }))
}

// leads reports whether a node leads one of its groups.
func (n *versionNode) leads() bool { return slices.ContainsFunc(n.groups(), (*raftpkg.DB).IsLeader) }

// A task counts as soon as two of three nodes have it. node-3 is one of the two
// and loses its disk, while node-2, which was down, comes back. A cluster of the
// two has no leader: it would be without the task. node-3 is a node that is down
// for the others, whatever they send it, until it was removed and added. It needs
// no restart and no other directory for that.
func TestANodeThatLostItsDiskIsDownUntilItIsAdded(t *testing.T) {
	parallelCluster(t)
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	for group := range c.shards {
		c.giveLead(group, one, c.nodes...)
	}
	two.stop()
	var tasks []string
	for range 10 {
		tasks = append(tasks, c.createTask())
	}
	three.stop()
	one.stop()

	c.loseDisk(three, one.server.URL)
	c.start(two, current, c.configured(two, nil))
	leads := func() bool { return two.leads() || three.leads() }
	if wait.Poll(5*time.Second, leads) { // the timeout for an election is one second
		t.Fatal("a node without the tasks leads a group")
	}
	expectNoMember(t, three, membership.NotAdded, "if it was a member before, it has to be removed first")

	c.start(one, current, c.configured(one, nil))
	c.waitHeld([]*versionNode{one, two}, c.nodes)
	expectTasks := func(on *versionNode) {
		t.Helper()
		for _, id := range tasks {
			if status, answer := doJSON(t, t.Context(), http.MethodGet, on.server.URL+pathTasks+"/"+id, fwdToken, nil, nil); status != http.StatusOK {
				t.Errorf("a task that was acknowledged, on %s: %d %s", on.id, status, answer)
			}
		}
	}
	expectTasks(one)
	expectTasks(two)
	if status, answer := c.operate(one, http.MethodPost, pathTransfer, map[string]string{"to": three.id}, nil); status == http.StatusOK {
		t.Errorf("the leadership goes to a node without data: %s", answer)
	}
	if status, answer := c.operate(one, http.MethodPost, pathMembers, memberOf(three), nil); status != http.StatusConflict || !strings.Contains(answer, "remove node-3 first") {
		t.Fatalf("a voter without its data is added: %d %s", status, answer)
	}
	for i, group := range three.groups() {
		if at := group.Progress(); at.LastIndex != 0 || at.Term != 0 {
			t.Errorf("the node that waits takes part in group %d: %+v", i, at)
		}
	}

	c.remove(one, three.id)
	c.add(one, three)
	waitReadiness(t, three.server.URL, "/readyz", http.StatusOK, bodyReadyRaft)
	c.expectMembers(one, one, two, three)
	expectTasks(three)
}
