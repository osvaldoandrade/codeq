package node

import (
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func create(t *testing.T, c *Cluster, n *Node) (id string) {
	t.Helper()
	var task domain.Task
	c.Call(n, http.MethodPost, "/tasks", `{"command":"render","payload":{"a":1}}`, http.StatusAccepted, &task)
	return task.ID
}

// has waits until a node has a task: a follower reads its own store, which can be behind.
func has(t *testing.T, n *Node, id string) {
	t.Helper()
	wait.Until(t, wait.DefaultTimeout, n.Settings.Raft.SelfID+" to have the task", func() bool {
		return n.Call(http.MethodGet, "/tasks/"+id, "", nil) == http.StatusOK
	})
}

func TestAClusterOutlivesItsLeader(t *testing.T) {
	Parallel(t)
	c := NewCluster(t, 3, func(s *Settings) { s.Persist("numShards", 2) })
	c.Start()
	leader := c.Leader(0)
	id := create(t, c, c.Others(leader)[0])

	leader.Kill()
	left := c.Others(leader)
	if len(left) != 2 {
		t.Fatalf("%d nodes are left", len(left))
	}
	next := c.Leader(0)
	for _, n := range left {
		has(t, n, id)
	}
	leader.Start()
	c.Agree()
	next.Halt()
	has(t, leader, id)
}

func TestALeaderThatIsCutOffStopsLeading(t *testing.T) {
	Parallel(t)
	c := NewCluster(t, 3)
	c.Start()
	old := c.Leader(0)
	c.Cut(old)
	wait.Until(t, electionTimeout, "the leader to notice", func() bool { return !old.Leads(0) })
	next := c.Leader(0)
	if next == old {
		t.Fatal("the node that is cut off still leads")
	}
	id := create(t, c, next)
	c.Heal(old)
	c.Agree()
	has(t, old, id)
}
