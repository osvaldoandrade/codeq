package server

import (
	"errors"
	"fmt"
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
	cluster := one.app.ClusterReport().ClusterID
	isBack := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"nodeId":"node-2","clusterId":%q}`, cluster)
	})
	two.handler.Store(isBack)
	unwritten := counterValue(t, "codeq_audit_write_failures_total")
	if status, answer, _ := c.leaveBehind(one, two.id); status != http.StatusConflict || !strings.Contains(answer, "it answers at "+two.server.URL) {
		t.Fatalf("a node that answers is left behind: %d %s", status, answer)
	}
	two.handler.Store(http.HandlerFunc(nil))
	for _, lost := range []*versionNode{three, two} {
		status, answer, outcome := c.leaveBehind(one, lost.id)
		if status != http.StatusAccepted || outcome.ID != lost.id || !outcome.Changed || outcome.Recovery == nil ||
			outcome.Recovery.Restart != one.id || !slices.Contains(outcome.Recovery.Lost, lost.id) || !slices.Contains(outcome.Recovery.Stay, one.id) {
			t.Fatalf("leave %s behind: %d %s", lost.id, status, answer)
		}
	}
	// Without a leader there is no audit trail, so the log has the refusal and both
	// orders.
	if got := counterValue(t, "codeq_audit_write_failures_total") - unwritten; got != 3 {
		t.Errorf("%v audit records could not be written, want 3", got)
	}
	if status, answer := c.operate(one, http.MethodDelete, pathMembers+"/"+two.id, nil, nil); status != http.StatusServiceUnavailable {
		t.Errorf("a removal without force = %d %s", status, answer)
	}
	var overview membership.Overview
	if status, answer := c.operate(one, http.MethodGet, pathMembers, nil, &overview); status != http.StatusOK || overview.Recovery == nil ||
		overview.Recovery.Restart != one.id || !slices.Equal(overview.Recovery.Lost, []string{two.id, three.id}) ||
		!slices.Equal(overview.Recovery.Stay, []string{one.id}) || len(overview.Groups[1].Members) != 3 {
		t.Errorf("the members before the restart: %d %s", status, answer)
	}

	// The first start dies between the two groups. A lost node is back when the next
	// one runs, and that comes too late: one group goes on without it already.
	settings := raftSettings(one.app.Config)
	one.stop()
	beginRecovery(t, one, settings, two.id, three.id)
	two.handler.Store(isBack)
	c.start(one, current, c.configured(one, nil))
	two.handler.Store(http.HandlerFunc(nil))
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

// Three of five nodes are lost. Of the two that are left each lacks the last tasks
// of one shard group, so each has to lead the group in which the other one is
// behind. One is told of all three and starts again. It waits for the other one,
// which was told of one and finds out about the rest.
func TestThoseWhoAreLeftGoOnTogether(t *testing.T) {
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

	lost := []*versionNode{three, four, five}
	for n, told := range map[*versionNode][]*versionNode{one: lost, two: lost[:1]} {
		for _, gone := range told {
			if status, answer, outcome := c.leaveBehind(n, gone.id); status != http.StatusAccepted || outcome.Recovery.Restart != n.id {
				t.Fatalf("%s leaves %s behind: %d %s", n.id, gone.id, status, answer)
			}
		}
	}
	c.restart(one, current, c.configured(one, nil))
	var (
		awaiting *membership.AwaitingError
		outdated *membership.OutdatedError
	)
	if err := one.app.CheckServing(); !errors.As(err, &awaiting) || !slices.Equal(awaiting.Nodes, []string{two.id}) {
		t.Errorf("node-1 is the only one that goes on: %v", err)
	}
	if status, body := healthGet(t, one.server.URL, "/readyz"); status != http.StatusServiceUnavailable || !strings.Contains(body, `{"name":"membership","status":"failed"}`) {
		t.Errorf("node-1 is ready: %d %s", status, body)
	}
	select {
	case err := <-two.app.Fatal:
		if !errors.As(err, &outdated) || !slices.Equal(outdated.Lost, []string{three.id, four.id, five.id}) {
			t.Errorf("node-2 stops: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("node-2 does not notice that node-1 has gone on")
	}
	if one.leads() || two.leads() {
		t.Error("somebody leads a group before both have gone on")
	}
	c.restart(two, current, c.configured(two, nil))
	c.waitHeld(left, left)
	for _, n := range left {
		for _, id := range tasks {
			if status, answer := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+id, fwdToken, nil, nil); status != http.StatusOK {
				t.Errorf("a task that one of the two had, on %s: %d %s", n.id, status, answer)
			}
		}
	}
	for _, gone := range lost { // each has a record
		if again := c.remove(two, gone.id); !again.Changed {
			t.Errorf("nothing was left of %s: %+v", gone.id, again)
		}
	}
	c.expectMembers(two, one, two)
}

// Two of four nodes are lost. One of the others has gone on without them and waits
// for the last one, which does not come back either. It says so to the operator, who
// gives that one up as well.
func TestANodeThatWaitsCanGiveUpAnother(t *testing.T) {
	c := newMemberCluster(t, 1, nil)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	four := c.newcomer("node-4", nil)
	c.add(one, four)
	kept := c.createTask()
	c.waitHeld([]*versionNode{one}, append(slices.Clone(c.nodes), four))
	three.stop()
	four.stop()
	for _, lost := range []string{three.id, four.id} {
		if status, answer, _ := c.leaveBehind(one, lost); status != http.StatusAccepted {
			t.Fatalf("leave %s behind: %d %s", lost, status, answer)
		}
	}
	c.restart(one, current, c.configured(one, nil))

	var overview membership.Overview
	if status, answer := c.operate(one, http.MethodGet, pathMembers, nil, &overview); status != http.StatusOK || overview.Recovery != nil ||
		!slices.Equal(overview.Awaited, []string{two.id}) || len(overview.Groups[0].Members) != 2 {
		t.Errorf("the members while node-1 waits: %d %s", status, answer)
	}
	for request, body := range map[string]any{
		"DELETE " + pathMembers + "/" + two.id: nil, "POST " + pathMembers: memberOf(two), "POST " + pathTransfer: nil,
	} {
		method, path, _ := strings.Cut(request, " ")
		if status, answer := c.operate(one, method, path, body, nil); status != http.StatusServiceUnavailable || !strings.Contains(answer, "waits until node-2 does the same") {
			t.Errorf("%s while node-1 waits = %d %s", request, status, answer)
		}
	}
	if status, answer, _ := c.leaveBehind(one, two.id); status != http.StatusConflict || !strings.Contains(answer, "it answers at "+two.server.URL) {
		t.Errorf("a node that answers is given up: %d %s", status, answer)
	}
	two.stop()
	if status, answer, outcome := c.leaveBehind(one, two.id); status != http.StatusAccepted || !slices.Equal(outcome.Recovery.Stay, []string{one.id}) {
		t.Fatalf("leave node-2 behind: %d %s", status, answer)
	}
	c.restart(one, current, c.configured(one, nil))
	c.waitHeld([]*versionNode{one}, []*versionNode{one})
	if status, answer := doJSON(t, t.Context(), http.MethodGet, one.server.URL+pathTasks+"/"+kept, fwdToken, nil, nil); status != http.StatusOK {
		t.Errorf("the task of before = %d %s", status, answer)
	}
	c.createTask()
	if overview := c.members(one); len(overview.Awaited) != 0 || len(overview.Groups[0].Members) != 1 {
		t.Errorf("the members afterwards: %+v", overview)
	}
}

// The power returns after one of three nodes was told to go on without the other
// two. Nobody has emptied their directories, so they are a quorum of the cluster
// they know: they have a leader and take writes before the third node is there. It
// keeps what it has, and the two stop as soon as it answers. While it runs they do
// not start at all.
func TestThoseLeftBehindStop(t *testing.T) {
	c := newMemberCluster(t, 2, nil)
	left, lost := c.nodes[0], c.nodes[1:]
	kept := []string{c.createTask()}
	c.waitHeld([]*versionNode{left}, c.nodes)
	for _, n := range lost {
		n.stop()
	}
	for _, n := range lost {
		if status, answer, _ := c.leaveBehind(left, n.id); status != http.StatusAccepted {
			t.Fatalf("leave %s behind: %d %s", n.id, status, answer)
		}
	}
	c.restart(left, current, c.configured(left, nil))
	for range 10 {
		kept = append(kept, c.createTask())
	}

	var gone *membership.LeftBehindError
	if err := c.tryStart(lost[0], current, c.configured(lost[0], nil)); !errors.As(err, &gone) || gone.ID != lost[0].id || gone.By != left.id {
		t.Fatalf("a node that was left behind starts next to the one that has gone on: %v", err)
	}

	left.stop()
	for _, n := range lost {
		c.start(n, current, c.configured(n, nil))
	}
	var own struct {
		ID string `json:"id"`
	}
	wait.Until(t, 30*time.Second, "the two that were left behind to take a write", func() bool {
		status, _ := doJSON(t, t.Context(), http.MethodPost, lost[1].server.URL+pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, &own)
		return status == http.StatusAccepted
	})
	c.start(left, current, c.configured(left, nil))
	for _, n := range lost {
		select {
		case err := <-n.app.Fatal:
			if !errors.As(err, &gone) || gone.ID != n.id || gone.By != left.id {
				t.Errorf("%s stops: %v", n.id, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s goes on", n.id)
		}
		n.stop()
	}
	c.expectMembers(left, left)
	holds := func(id string) int {
		status, _ := doJSON(t, t.Context(), http.MethodGet, left.server.URL+pathTasks+"/"+id, fwdToken, nil, nil)
		return status
	}
	for _, id := range kept {
		if status := holds(id); status != http.StatusOK {
			t.Errorf("a task of the node that has gone on: %d", status)
		}
	}
	if status := holds(own.ID); status != http.StatusNotFound {
		t.Errorf("a task of the two that were left behind: %d", status)
	}

	// With an empty directory a node is one like any other: it can start again, and
	// leave and come back with its data.
	again := lost[0]
	c.loseDisk(again, left.server.URL)
	c.add(left, again)
	c.restart(again, current, c.configured(again, nil))
	c.expectMembers(left, left, again)
	c.change(left, http.MethodDelete, pathMembers+"/"+again.id+"?force=true", nil)
	c.add(left, again)
	c.expectMembers(left, left, again)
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

// beginRecovery does what a start does that dies after the first of two groups has
// gone on without the lost members.
func beginRecovery(t *testing.T, n *versionNode, settings raftpkg.Config, lost ...string) {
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
	next := membership.History{Losses: lost, Stayed: []string{n.id}, Phase: membership.Recovering}
	group, err := raftpkg.Stored(settings, db.Writer())
	if err == nil {
		err = datadir.BeginRecovery(db.Raw(), next)
	}
	if err == nil {
		err = raftpkg.Recover(settings, db.Writer(), group.Only(next.Stayed))
	}
	if err != nil {
		t.Fatal(err)
	}
}
