package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/restore"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// leadsAll makes a node the leader of every group, as an operator does it.
func (c *memberCluster) leadsAll(n *versionNode) *versionNode {
	c.t.Helper()
	wait.Until(c.t, time.Minute, n.id+" to lead every group", func() bool {
		c.change(n, http.MethodPost, pathTransfer, map[string]string{"to": n.id})
		return !slices.ContainsFunc(n.groups(), func(g *raftpkg.DB) bool { return !g.IsLeader() })
	})
	return n
}

// backUp takes a backup as an operator does: one node leads every group first. An
// election can still come in between, and then the operator repeats both.
func (c *memberCluster) backUp(leader, through *versionNode) (path string) {
	c.t.Helper()
	wait.Until(c.t, time.Minute, "a backup", func() bool {
		c.leadsAll(leader)
		answer := askForBackup(c.t, through)
		if answer.status == http.StatusConflict || answer.status == http.StatusServiceUnavailable {
			return false
		}
		path = saveAnswer(c.t, answer)
		return true
	})
	return path
}

// newRestoredCluster returns a cluster with the state of a backup. Only its first
// node runs. The settings name the two others, and nobody is there.
func newRestoredCluster(t *testing.T, shards int, backup string, every func(*config.Config)) (*memberCluster, restore.Result) {
	t.Helper()
	c := &memberCluster{versionCluster: newVersionCluster(t), shards: shards, every: every}
	for _, n := range c.nodes {
		c.raftPeers[n.id] = c.freeRaftAddr()
	}
	first := c.nodes[0]
	done := restoreInto(t, first, backup)
	c.start(first, current, c.configured(first, nil))
	first.waitLead(t)
	return c, done
}

// watchPositions asks what is known about the positions in the logs until it is
// stopped: the node that catches up for its own state, and another one for the
// members. No answer may take long, wherever a log begins.
func (c *memberCluster) watchPositions(catchesUp, other *versionNode) (stop func() (answers int)) {
	ctx, cancel := context.WithCancel(c.t.Context())
	answers, ended := 0, make(chan struct{})
	go func() {
		defer close(ended)
		for ctx.Err() == nil {
			for _, url := range []string{catchesUp.server.URL + "/v1/codeq/raft/status", catchesUp.server.URL + pathCluster + "/node", other.server.URL + pathMembers} {
				one, done := context.WithTimeout(context.Background(), 10*time.Second)
				status, body := doJSON(c.t, one, http.MethodGet, url, fwdToken, nil, nil)
				if one.Err() != nil {
					c.t.Errorf("GET %s had no answer within 10 s", url)
				}
				done()
				if status == http.StatusOK {
					answers++
				} else if status != http.StatusServiceUnavailable {
					c.t.Errorf("GET %s = %d %s", url, status, body)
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
func (c *memberCluster) expectSamePosition(through *versionNode, since time.Time) {
	c.t.Helper()
	var overview membership.Overview
	wait.Until(c.t, time.Minute, "every member to hold the last entry", func() bool {
		overview = c.members(through)
		for i, g := range overview.Groups {
			last := through.groups()[i].Progress().LastIndex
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
func (c *memberCluster) expectBegan(since time.Time, nodes ...*versionNode) {
	c.t.Helper()
	terms := make([]uint64, len(nodes))
	for i, n := range nodes {
		var node membership.Node
		if status, answer := c.operate(n, http.MethodGet, pathCluster+"/node", nil, &node); status != http.StatusOK {
			c.t.Fatalf("GET %s/node on %s = %d %s", pathCluster, n.id, status, answer)
		}
		terms[i] = node.Began
	}
	if terms[0] < uint64(since.UnixMicro()) || len(slices.Compact(slices.Clone(terms))) != 1 {
		c.t.Errorf("the nodes say that the cluster began in the terms %d, want the time of the restore from all", terms)
	}
}

// The way back from the loss of every node, as docs/recovery.md describes it: a
// backup of a cluster that takes writes, one node that begins with its state, and
// two that are added to it. Then the restored node dies as well, and what it brought
// has to be on the others.
func TestARestoredNodeBecomesAClusterAgain(t *testing.T) {
	parallelCluster(t)
	const shards = 2
	start := time.Now()
	old := newMemberCluster(t, shards, lastingLead)
	before := settle(newFinishedClient(t, old.nodes[0].server.URL))
	saw := before.sees()
	l := startProducers(t, old.nodes...)
	wait.Until(t, time.Minute, "some tasks", func() bool { return len(l.before(time.Now())) >= 200 })
	backup := old.backUp(old.nodes[1], old.nodes[2])
	oldID := old.nodes[0].app.ClusterReport().ClusterID
	l.stop()
	for _, n := range old.nodes {
		n.stop()
	}

	for name, mux := range map[string]bool{"one listener": true, "a port for each group": false} {
		t.Run(name, func(t *testing.T) {
			// Nearly nothing of the log is kept, so who falls behind needs a snapshot.
			c, done := newRestoredCluster(t, shards, backup, func(cfg *config.Config) { cfg.Raft.MuxEnabled, cfg.Raft.TrailingLogs = mux, 1 })
			first, second, third := c.nodes[0], c.nodes[1], c.nodes[2]
			acknowledged := l.before(done.Backup.CapturedAt())
			if len(acknowledged) < 200 {
				t.Fatalf("%d tasks were acknowledged before the backup", len(acknowledged))
			}
			c.expectMembers(first, first)
			if id := first.app.ClusterReport().ClusterID; id != done.ClusterID || id == oldID || done.Backup.ClusterID != oldID {
				t.Errorf("the restored cluster is %s, the restore says %+v and the old one was %s", id, done, oldID)
			}

			for _, n := range []*versionNode{second, third} {
				c.start(n, current, c.joining(n, c.raftPeers[n.id], nil))
				c.add(first, n)
			}
			c.expectMembers(second, c.nodes...)

			third.stop()
			c.leadsAll(first)
			fill(t, first, 8<<20)
			for range 20 { // Raft takes no snapshot right after a change of members
				c.createTask()
			}
			for i, g := range first.groups() {
				if err := g.Snapshot(); err != nil {
					t.Fatalf("snapshot of group %d: %v", i, err)
				}
			}
			c.start(third, current, c.joining(third, c.raftPeers[third.id], nil))
			stop := c.watchPositions(third, second)
			c.expectSamePosition(first, start)
			if answers := stop(); answers == 0 {
				t.Error("nobody has answered where the logs are")
			}
			c.expectBegan(start, first, second, third)
			for i, g := range third.groups() {
				if got, err := g.SnapshotDiskUsage(); err != nil || got.LatestBytes == 0 {
					t.Errorf("node-3 has %+v, %v in group %d; it got no snapshot", got, err, i)
				}
			}

			first.stop()
			for _, n := range []*versionNode{second, third} {
				for _, id := range acknowledged {
					if status, body := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+id, fwdToken, nil, nil); status != http.StatusOK {
						t.Fatalf("task %s was acknowledged before the backup, and %s answers %d %s", id, n.id, status, body)
					}
				}
			}
			// Only a leader knows what it does with the tasks of a queue, and a new one
			// has to count first what the workers hold.
			c.leadsAll(second)
			after := *before
			after.finishedClient = newFinishedClient(t, second.server.URL)
			held := "/admin/queues/" + queueHeld
			wait.Until(t, 20*time.Second, "the new leader to know what the workers hold", func() bool {
				return after.call(http.StatusOK, http.MethodGet, held, "", nil) == saw[held]
			})
			after.requireSame(saw)
			after.goOn()
			t.Logf("both members have all %d tasks", len(acknowledged))
		})
	}
}

// createOn creates tasks on the node that leads every group and returns their IDs.
func (c *memberCluster) createOn(n *versionNode, tasks int) []string {
	c.t.Helper()
	ids := make([]string, tasks)
	for i := range ids {
		var task struct {
			ID string `json:"id"`
		}
		body := map[string]any{keyCommand: fwdCommand, keyPayload: i}
		if status, answer := c.operate(n, http.MethodPost, pathTasks, body, &task); status != http.StatusAccepted {
			c.t.Fatalf("a task on %s = %d %s", n.id, status, answer)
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
	parallelCluster(t)
	const shards = 2
	c := newMemberCluster(t, shards, func(cfg *config.Config) { cfg.Raft.TrailingLogs = 1 })
	first, second, third := c.nodes[0], c.nodes[1], c.nodes[2]
	shared := c.createOn(c.leadsAll(second), 20)
	backup := c.backUp(second, third)
	oldID := second.app.ClusterReport().ClusterID
	// What the old leader sends to a node that lacks something is a snapshot. Raft takes
	// none before the node has applied the newest entry about the members, which a
	// transfer writes as well, and a follower hears late that it is committed.
	for _, n := range c.nodes {
		for i, g := range n.groups() {
			wait.Until(t, wait.DefaultTimeout, fmt.Sprintf("a snapshot of group %d on %s", i, n.id), func() bool { return g.Snapshot() == nil })
		}
	}

	first.stop()
	first.dir = t.TempDir() + "/pebble"
	done := restoreInto(t, first, backup)
	foreign := func(n *versionNode, own, other string) {
		t.Helper()
		var refused *clusterversion.ForeignClusterError
		if err := c.tryStart(n, current, c.configured(n, nil)); !errors.As(err, &refused) || refused.Own != own || refused.Other != other {
			t.Fatalf("%s starts next to the other cluster: %v", n.id, err)
		}
	}
	foreign(first, done.ClusterID, oldID)
	second.stop()
	third.stop()
	c.start(first, current, c.configured(first, nil))
	first.waitLead(t)
	foreign(second, oldID, done.ClusterID)
	foreign(third, oldID, done.ClusterID)

	answers := first.handler.Swap(http.HandlerFunc(nil))
	c.start(second, current, c.configured(second, nil))
	c.start(third, current, c.configured(third, nil))
	first.handler.Store(answers)
	for group := range shards {
		c.leaderOf(group, second, third)
	}
	ofTheOld, ofTheNew := c.createOn(c.leadsAll(second), 20), c.createOn(first, 20)
	for _, tc := range []struct {
		n              *versionNode
		cluster        string
		has, hasNoneOf []string
	}{{first, done.ClusterID, ofTheNew, ofTheOld}, {second, oldID, ofTheOld, ofTheNew}} {
		if id := tc.n.app.ClusterReport().ClusterID; id != tc.cluster {
			t.Errorf("%s is in cluster %s, want %s", tc.n.id, id, tc.cluster)
		}
		for status, ids := range map[int][]string{http.StatusOK: slices.Concat(shared, tc.has), http.StatusNotFound: tc.hasNoneOf} {
			for _, id := range ids {
				if got, body := c.operate(tc.n, http.MethodGet, pathTasks+"/"+id, nil, nil); got != status {
					t.Fatalf("GET task %s on %s = %d %s, want %d", id, tc.n.id, got, body, status)
				}
			}
		}
	}
}
