package cluster

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// leadsAll makes a node the leader of every group, as an operator does it.
func (c *memberCluster) leadsAll(n *suite.Member) *suite.Member {
	c.T.Helper()
	wait.Until(c.T, time.Minute, n.ID+" to lead every group", func() bool {
		c.change(n, http.MethodPost, "/v1/codeq/admin/cluster/transfer", map[string]string{"to": n.ID})
		return leadsEvery(n)
	})
	return n
}

// backUp takes a backup as an operator does: one node leads every group first. An
// election can still come in between, and then the operator repeats both.
func (c *memberCluster) backUp(leader, through *suite.Member) (path string) {
	c.T.Helper()
	wait.Until(c.T, time.Minute, "a backup", func() bool {
		c.leadsAll(leader)
		answer := askForBackup(c.T, through)
		if answer.status == http.StatusConflict || answer.status == http.StatusServiceUnavailable {
			return false
		}
		path = saveAnswer(c.T, answer)
		return true
	})
	return path
}

// newRestoredCluster returns a cluster with the state of a backup. Only its first
// node runs. The settings name the two others, and nobody is there.
func newRestoredCluster(t *testing.T, shards int, backup string, every func(*node.Settings)) (*memberCluster, restored) {
	t.Helper()
	c := &memberCluster{Cluster: suite.NewCluster(t), shards: shards, every: every}
	for _, n := range c.Nodes {
		c.RaftPeers[n.ID] = c.freeRaftAddr()
	}
	first := c.Nodes[0]
	done := restoreInto(t, first, backup)
	c.Start(first, c.configured(first, nil))
	waitLead(first, t)
	return c, done
}

// watchPositions asks what is known about the positions in the logs until it is
// stopped: the node that catches up for its own state, and another one for the
// members. No answer may take long, wherever a log begins.
func (c *memberCluster) watchPositions(catchesUp, other *suite.Member) (stop func() (answers int)) {
	ctx, cancel := context.WithCancel(c.T.Context())
	answers, ended := 0, make(chan struct{})
	go func() {
		defer close(ended)
		for ctx.Err() == nil {
			for _, url := range []string{catchesUp.URL() + "/v1/codeq/raft/status", catchesUp.URL() + "/v1/codeq/admin/cluster/node", other.URL() + "/v1/codeq/admin/cluster/members"} {
				one, done := context.WithTimeout(context.Background(), 10*time.Second)
				status, body := suite.DoJSON(c.T, one, http.MethodGet, url, "dev-token", nil, nil)
				if one.Err() != nil {
					c.T.Errorf("GET %s had no answer within 10 s", url)
				}
				done()
				if status == http.StatusOK {
					answers++
				} else if status != http.StatusServiceUnavailable {
					c.T.Errorf("GET %s = %d %s", url, status, body)
				}
			}
			<-time.After(10 * time.Millisecond)
		}
	}()
	return func() int { cancel(); <-ended; return answers }
}

// expectSamePosition waits until every member holds the last entry of every group.
// The log of a restored cluster begins at the time of its first start, so the
// numbers are large, and they have to arrive exactly.
func (c *memberCluster) expectSamePosition(through *suite.Member, since time.Time) {
	c.T.Helper()
	var overview adminclient.Cluster
	wait.Until(c.T, time.Minute, "every member to hold the last entry", func() bool {
		overview = c.members(through)
		for i, g := range overview.Shards {
			last := c.view(through).Groups[i].LastIndex
			for _, m := range g.Members {
				if *m.AppliedIndex != last || last < uint64(since.UnixMicro()) {
					return false
				}
			}
		}
		return true
	})
}

// expectBegan checks that every node knows in which term the cluster began. They
// refuse the nodes of the old cluster by that.
func (c *memberCluster) expectBegan(since time.Time, nodes ...*suite.Member) {
	c.T.Helper()
	terms := make([]uint64, len(nodes))
	for i, n := range nodes {
		terms[i] = c.view(n).Began
	}
	if terms[0] < uint64(since.UnixMicro()) || len(slices.Compact(slices.Clone(terms))) != 1 {
		c.T.Errorf("the nodes say that the cluster began in the terms %d, want the time of the restore from all", terms)
	}
}

// The way back from the loss of every node, as docs/recovery.md describes it: a
// backup of a cluster that takes writes, one node that begins with its state, and
// two that are added to it. Then the restored node dies as well, and what it brought
// has to be on the others.
func TestARestoredNodeBecomesAClusterAgain(t *testing.T) {
	node.Parallel(t)
	const shards = 2
	start := time.Now()
	old := newMemberCluster(t, shards, lastingLead)
	before := settle(suite.NewFinishedClient(t, old.Nodes[0].URL()))
	saw := before.sees()
	l := startProducers(t, old.Nodes...)
	wait.Until(t, time.Minute, "some tasks", func() bool { return len(l.before(time.Now())) >= 200 })
	backup := old.backUp(old.Nodes[1], old.Nodes[2])
	oldID := old.Nodes[0].Report().ClusterID
	l.stop()
	for _, n := range old.Nodes {
		n.Stop()
	}

	for name, mux := range map[string]bool{"one listener": true, "a port for each group": false} {
		t.Run(name, func(t *testing.T) {
			c, done := newRestoredCluster(t, shards, backup, func(cfg *node.Settings) { cfg.Raft.MuxEnabled, cfg.Raft.TrailingLogs = mux, 1 })
			first, second, third := c.Nodes[0], c.Nodes[1], c.Nodes[2]
			acknowledged := l.before(done.Backup.CapturedAt())
			if len(acknowledged) < 200 {
				t.Fatalf("%d tasks were acknowledged before the backup", len(acknowledged))
			}
			c.expectMembers(first, first)
			if id := first.Report().ClusterID; id != done.ClusterID || id == oldID || done.Backup.ClusterID != oldID {
				t.Errorf("the restored cluster is %s, the restore says %+v and the old one was %s", id, done, oldID)
			}

			for _, n := range []*suite.Member{second, third} {
				c.Start(n, c.joining(n, c.RaftPeers[n.ID], nil))
				c.add(first, n)
			}
			c.expectMembers(second, c.Nodes...)

			third.Stop()
			c.leadsAll(first)
			fill(t, first, 8<<20)
			for range 20 {
				c.createTask()
			}
			c.Start(third, c.joining(third, c.RaftPeers[third.ID], nil))
			stop := c.watchPositions(third, second)
			c.expectSamePosition(first, start)
			if answers := stop(); answers == 0 {
				t.Error("nobody has answered where the logs are")
			}
			c.expectBegan(start, first, second, third)

			first.Stop()
			for _, n := range []*suite.Member{second, third} {
				for _, id := range acknowledged {
					if status, body := suite.DoJSON(t, t.Context(), http.MethodGet, n.URL()+"/v1/codeq/tasks/"+id, "dev-token", nil, nil); status != http.StatusOK {
						t.Fatalf("task %s was acknowledged before the backup, and %s answers %d %s", id, n.ID, status, body)
					}
				}
			}
			// Only a leader knows what it does with the tasks of a queue, and a new one
			// has to count first what the workers hold.
			c.leadsAll(second)
			after := *before
			after.FinishedClient = suite.NewFinishedClient(t, second.URL())
			held := "/admin/queues/" + queueHeld
			wait.Until(t, 20*time.Second, "the new leader to know what the workers hold", func() bool {
				return after.Call(http.StatusOK, http.MethodGet, held, "", nil) == saw[held]
			})
			after.requireSame(saw)
			after.goOn()
			t.Logf("both members have all %d tasks", len(acknowledged))
		})
	}
}

// createOn creates tasks on the node that leads every group and returns their IDs.
func (c *memberCluster) createOn(n *suite.Member, tasks int) []string {
	c.T.Helper()
	ids := make([]string, tasks)
	for i := range ids {
		var task struct {
			ID string `json:"id"`
		}
		body := map[string]any{"command": "GENERATE_MASTER", "payload": i}
		if status, answer := c.operate(n, http.MethodPost, "/v1/codeq/tasks", body, &task); status != http.StatusAccepted {
			c.T.Fatalf("a task on %s = %d %s", n.ID, status, answer)
		}
		ids[i] = task.ID
	}
	return ids
}

// The nodes of the old cluster have the names and the addresses of the new ones.
// None of them starts while a node of the other cluster answers. If they run side
// by side all the same, because nobody answered in time, neither cluster gets
// anything of the other.
func TestNodesOfTheOldClusterComeBack(t *testing.T) {
	node.Parallel(t)
	const shards = 2
	c := newMemberCluster(t, shards, func(cfg *node.Settings) { cfg.Raft.TrailingLogs = 1 })
	first, second, third := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	shared := c.createOn(c.leadsAll(second), 20)
	backup := c.backUp(second, third)
	oldID := second.Report().ClusterID
	first.Stop()
	first.Dir = filepath.Join(t.TempDir(), "store")
	done := restoreInto(t, first, backup)
	refused := func(n *suite.Member, own, other string) {
		t.Helper()
		if err := c.TryStart(n, c.configured(n, nil)); err == nil || !says(err.Error(), foreign(own, other)...) {
			t.Fatalf("%s starts next to the other cluster: %v", n.ID, err)
		}
	}
	refused(first, done.ClusterID, oldID)
	second.Stop()
	third.Stop()
	c.Start(first, c.configured(first, nil))
	waitLead(first, t)
	refused(second, oldID, done.ClusterID)
	refused(third, oldID, done.ClusterID)

	first.Meddle(func(w http.ResponseWriter, r *http.Request, _ http.Handler) { node.Unavailable.ServeHTTP(w, r) })
	c.Start(second, c.configured(second, nil))
	c.Start(third, c.configured(third, nil))
	first.Meddle(nil)
	for group := range shards {
		c.leaderOf(group, second, third)
	}
	ofTheOld, ofTheNew := c.createOn(c.leadsAll(second), 20), c.createOn(first, 20)
	for _, tc := range []struct {
		n              *suite.Member
		cluster        string
		has, hasNoneOf []string
	}{{first, done.ClusterID, ofTheNew, ofTheOld}, {second, oldID, ofTheOld, ofTheNew}} {
		if id := tc.n.Report().ClusterID; id != tc.cluster {
			t.Errorf("%s is in cluster %s, want %s", tc.n.ID, id, tc.cluster)
		}
		for status, ids := range map[int][]string{http.StatusOK: slices.Concat(shared, tc.has), http.StatusNotFound: tc.hasNoneOf} {
			for _, id := range ids {
				if got, body := c.operate(tc.n, http.MethodGet, "/v1/codeq/tasks/"+id, nil, nil); got != status {
					t.Fatalf("GET task %s on %s = %d %s, want %d", id, tc.n.ID, got, body, status)
				}
			}
		}
	}
}
