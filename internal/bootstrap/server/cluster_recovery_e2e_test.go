package server

import (
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// Two of three nodes are lost for good, so no leader is left who could remove
// them. The third is told to go on alone when it starts the next time. It has
// every task, and the cluster grows again from there.
func TestAClusterGoesOnWithoutItsQuorum(t *testing.T) {
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	l := startWorkload(t, c.nodes...)
	l.end()
	c.waitHeld([]*versionNode{one}, c.nodes)
	two.stop()
	three.stop()

	// Nobody can tell a lost node from one that is cut off, so it is asked again.
	two.handler.Store(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"nodeId":"node-2"}`) }))
	if status, answer, _ := c.leaveBehind(one, two.id); status != http.StatusConflict || !strings.Contains(answer, "it answers at "+two.server.URL) {
		t.Fatalf("a node that answers is left behind: %d %s", status, answer)
	}
	two.handler.Store(http.HandlerFunc(nil))
	for _, lost := range []*versionNode{three, two} {
		status, answer, outcome := c.leaveBehind(one, lost.id)
		if want := (membership.Outcome{ID: lost.id, Groups: 2, Changed: true, Restart: one.id}); status != http.StatusAccepted || outcome != want {
			t.Fatalf("leave %s behind: %d %s, want %+v", lost.id, status, answer, want)
		}
	}
	if status, answer := c.operate(one, http.MethodDelete, pathMembers+"/"+two.id, nil, nil); status != http.StatusServiceUnavailable {
		t.Errorf("a removal without force = %d %s", status, answer)
	}
	var overview membership.Overview
	if status, answer := c.operate(one, http.MethodGet, pathMembers, nil, &overview); status != http.StatusOK || overview.Recovery == nil ||
		overview.Recovery.Restart != one.id || !slices.Equal(overview.Recovery.Lost, []string{two.id, three.id}) || len(overview.Groups[1].Members) != 3 {
		t.Errorf("the members before the restart: %d %s", status, answer)
	}

	// The first start dies between the two groups, and the next one goes on.
	settings := raftSettings(one.app.Config)
	one.stop()
	recoverFirstGroup(t, one, settings)
	c.start(one, current, c.configured(one, nil))
	c.expectMembers(one, one)
	if overview := c.members(one); overview.Recovery != nil {
		t.Errorf("the recovery is still to come: %+v", overview.Recovery)
	}
	if again := c.remove(one, two.id); again.Changed {
		t.Errorf("node-2 was still there: %+v", again)
	}

	four, five := c.newcomer("node-4", nil), c.newcomer("node-5", nil)
	c.add(one, four)
	c.add(one, five)
	c.expectMembers(five, one, four, five)
	startWorkload(t, one, four, five).expectKept(t, four)
	l.expectKept(t, five)
}

// Three of five nodes are lost. Of the two that are left each lacks the last
// tasks of one shard group, so each has to be the leader of the other one's
// group. Neither can be before both know that the lost ones do not count.
func TestEverySurvivorIsToldWhoIsLost(t *testing.T) {
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	four, five := c.newcomer("node-4", nil), c.newcomer("node-5", nil)
	c.add(one, four)
	c.add(one, five)

	one.stop()
	two.stop()
	behind := []shardCopy{copyShard(t, one, 1), copyShard(t, two, 0)}
	c.start(one, current, c.configured(one, nil))
	c.start(two, current, c.configured(two, nil))
	var tasks []string
	for range 20 { // enough for some in each group
		tasks = append(tasks, c.createTask())
	}
	all := []*versionNode{one, two, three, four, five}
	c.waitHeld([]*versionNode{one, two}, all)
	for _, n := range all {
		n.stop()
	}
	for _, shard := range behind {
		shard.putBack(t)
	}
	left := []*versionNode{one, two}
	for _, n := range left {
		c.start(n, current, c.configured(n, nil))
	}
	for group, ahead := range left {
		if at, other := ahead.groups()[group].Progress(), left[1-group].groups()[group].Progress(); at.LastIndex <= other.LastIndex {
			t.Fatalf("%s is at %+v in group %d and the other one at %+v; it has to be ahead", ahead.id, at, group, other)
		}
	}

	for _, n := range left {
		for _, lost := range []*versionNode{three, four, five} {
			if status, answer, outcome := c.leaveBehind(n, lost.id); status != http.StatusAccepted || outcome.Restart != n.id {
				t.Fatalf("%s leaves %s behind: %d %s", n.id, lost.id, status, answer)
			}
		}
	}
	for _, n := range left {
		n.stop()
	}
	for _, n := range left {
		c.start(n, current, c.configured(n, nil))
	}
	c.waitHeld(left, left)
	for _, n := range left {
		for _, id := range tasks {
			if status, answer := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+id, fwdToken, nil, nil); status != http.StatusOK {
				t.Errorf("a task that one of the two had, on %s: %d %s", n.id, status, answer)
			}
		}
	}
	for _, lost := range []*versionNode{three, four, five} { // each has a record
		if again := c.remove(two, lost.id); !again.Changed {
			t.Errorf("nothing was left of %s: %+v", lost.id, again)
		}
	}
	c.expectMembers(two, one, two)
}

// shardCopy is what a node had in one of its shards at some time.
type shardCopy struct{ shard, copied string }

// copyShard keeps a shard of a node that is stopped.
func copyShard(t *testing.T, n *versionNode, shard int) shardCopy {
	t.Helper()
	c := shardCopy{shard: datadir.ShardPath(n.dir, 2, shard), copied: t.TempDir() + "/copy"}
	if err := os.CopyFS(c.copied, os.DirFS(c.shard)); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c shardCopy) putBack(t *testing.T) {
	t.Helper()
	if err := errors.Join(os.RemoveAll(c.shard), os.CopyFS(c.shard, os.DirFS(c.copied))); err != nil {
		t.Fatal(err)
	}
}

// waitHeld waits until the stores of some nodes have everything that the leaders
// among all of them have.
func (c *memberCluster) waitHeld(on, among []*versionNode) {
	c.t.Helper()
	wait.Until(c.t, 30*time.Second, "the stores to hold everything", func() bool {
		for group := range c.shards {
			last := c.leaderOf(group, among...).groups()[group].Progress().LastIndex
			if slices.ContainsFunc(on, func(n *versionNode) bool { return n.groups()[group].Progress().AppliedIndex < last }) {
				return false
			}
		}
		return true
	})
}

// leaveBehind asks a node for a forced removal until it gives an answer that is
// final. It gives none before it has heard of no leader for a while.
func (c *memberCluster) leaveBehind(through *versionNode, id string) (status int, answer string, outcome membership.Outcome) {
	c.t.Helper()
	wait.Until(c.t, membership.LostAfter+30*time.Second, "an answer about "+id, func() bool {
		status, answer = c.operate(through, http.MethodDelete, pathMembers+"/"+id+"?force=true", nil, &outcome)
		return status != http.StatusServiceUnavailable
	})
	return status, answer, outcome
}

// recoverFirstGroup does what a start does that dies after the first of two
// groups.
func recoverFirstGroup(t *testing.T, n *versionNode, settings raftpkg.Config) {
	t.Helper()
	settings.Path = datadir.ShardPath(n.dir, 2, 0)
	db, err := pebblestore.Open(pebblestore.Options{Path: settings.Path, FsyncOnCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	settings.StoreMarks, settings.Applied = db.OpenMarks(), db.NoteApplied
	plan, err := datadir.Recovery(db.Raw())
	if err == nil {
		err = raftpkg.Recover(settings, db.Writer(), plan.Groups[0].Servers)
	}
	if err != nil {
		t.Fatal(err)
	}
}
