package server

import (
	"io"
	"net/http"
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
	wait.Until(t, 30*time.Second, "node-1 to hold everything", func() bool {
		return !slices.ContainsFunc([]int{0, 1}, func(group int) bool {
			leader := c.leaderOf(group, c.nodes...)
			return one.groups()[group].Progress().AppliedIndex < leader.groups()[group].Progress().LastIndex
		})
	})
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
