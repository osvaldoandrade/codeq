package cluster

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// Two of three nodes are lost for good, so no leader is left who could remove
// them. The third is told to go on alone when it starts the next time. It has
// every task, and the cluster grows again from there.
func TestAClusterGoesOnWithoutItsQuorum(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	l := startWorkload(t, c.Nodes...)
	l.end()
	c.waitHeld([]*suite.Member{one}, c.Nodes)
	two.Stop()
	three.Stop()

	// Nobody can tell a lost node from one that is cut off, so it is asked again.
	isBack := answersAs(two, one.Report().ClusterID)
	two.WhileDown(isBack)
	unwritten := unwrittenRecords(one)
	if status, answer, _ := c.leaveBehind(one, two.ID); status != http.StatusConflict || !strings.Contains(answer, "it answers at "+two.URL()) {
		t.Fatalf("a node that answers is left behind: %d %s", status, answer)
	}
	two.WhileDown(node.Unavailable)
	for _, lost := range []*suite.Member{three, two} {
		status, answer, outcome := c.leaveBehind(one, lost.ID)
		if status != http.StatusAccepted || outcome.ID != lost.ID || !outcome.Changed || outcome.Recovery == nil ||
			outcome.Recovery.Restart != one.ID || !slices.Contains(outcome.Recovery.Lost, lost.ID) || !slices.Contains(outcome.Recovery.Stay, one.ID) {
			t.Fatalf("leave %s behind: %d %s", lost.ID, status, answer)
		}
	}
	// Without a leader there is no audit trail, so the log has the refusal and both
	// orders.
	if got := unwrittenRecords(one) - unwritten; got != 3 {
		t.Errorf("%v audit records could not be written, want 3", got)
	}
	if status, answer := c.operate(one, http.MethodDelete, "/v1/codeq/admin/cluster/members/"+two.ID, nil, nil); status != http.StatusServiceUnavailable {
		t.Errorf("a removal without force = %d %s", status, answer)
	}
	var overview adminclient.Cluster
	if status, answer := c.operate(one, http.MethodGet, "/v1/codeq/admin/cluster/members", nil, &overview); status != http.StatusOK || overview.Recovery == nil ||
		overview.Recovery.Restart != one.ID || !slices.Equal(overview.Recovery.Lost, []string{two.ID, three.ID}) ||
		!slices.Equal(overview.Recovery.Stay, []string{one.ID}) || len(overview.Shards[1].Members) != 3 {
		t.Errorf("the members before the restart: %d %s", status, answer)
	}

	c.Restart(one, c.configured(one, nil))
	c.expectMembers(one, one)
	if overview := c.members(one); overview.Recovery != nil {
		t.Errorf("the recovery is still to come: %+v", overview.Recovery)
	}
	if again := c.remove(one, two.ID); again.Changed {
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
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	four, five := c.newcomer("node-4", nil), c.newcomer("node-5", nil)
	c.add(one, four)
	c.add(one, five)

	one.Stop()
	two.Stop()
	behind := []shardCopy{copyShard(t, one, 1), copyShard(t, two, 0)}
	c.Start(one, c.configured(one, nil))
	c.Start(two, c.configured(two, nil))
	var tasks []string
	for range 20 { // enough for some in each group
		tasks = append(tasks, c.createTask())
	}
	all := []*suite.Member{one, two, three, four, five}
	c.waitHeld([]*suite.Member{one, two}, all)
	for _, n := range all {
		n.Stop()
	}
	for _, shard := range behind {
		shard.putBack(t)
	}
	left := []*suite.Member{one, two}
	for _, n := range left {
		c.Start(n, c.configured(n, nil))
	}
	for group, ahead := range left {
		if at, other := c.view(ahead).Groups[group], c.view(left[1-group]).Groups[group]; at.LastIndex <= other.LastIndex {
			t.Fatalf("%s is at %+v in group %d and the other one at %+v; it has to be ahead", ahead.ID, at, group, other)
		}
	}

	lost := []*suite.Member{three, four, five}
	for n, told := range map[*suite.Member][]*suite.Member{one: lost, two: lost[:1]} {
		for _, gone := range told {
			if status, answer, outcome := c.leaveBehind(n, gone.ID); status != http.StatusAccepted || outcome.Recovery.Restart != n.ID {
				t.Fatalf("%s leaves %s behind: %d %s", n.ID, gone.ID, status, answer)
			}
		}
	}
	c.Restart(one, c.configured(one, nil))
	waitNoMember(t, one.URL(), awaits(two.ID), false)
	if said := awaitEnd(t, two); !says(said, "the cluster has gone on without "+three.ID+", "+four.ID+", "+five.ID+" after") {
		t.Errorf("node-2 stops: %s", said)
	}
	if leads(one) {
		t.Error("somebody leads a group before both have gone on")
	}
	c.Start(two, c.configured(two, nil))
	c.waitHeld(left, left)
	for _, n := range left {
		for _, id := range tasks {
			if status, answer := suite.DoJSON(t, t.Context(), http.MethodGet, n.URL()+"/v1/codeq/tasks/"+id, "dev-token", nil, nil); status != http.StatusOK {
				t.Errorf("a task that one of the two had, on %s: %d %s", n.ID, status, answer)
			}
		}
	}
	for _, gone := range lost { // each has a record
		if again := c.remove(two, gone.ID); !again.Changed {
			t.Errorf("nothing was left of %s: %+v", gone.ID, again)
		}
	}
	c.expectMembers(two, one, two)
}

// Two of four nodes are lost. One of the others has gone on without them and waits
// for the last one, which does not come back either. It says so to the operator, who
// gives that one up as well.
func TestANodeThatWaitsCanGiveUpAnother(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 1, nil)
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	four := c.newcomer("node-4", nil)
	c.add(one, four)
	kept := c.createTask()
	c.waitHeld([]*suite.Member{one}, append(slices.Clone(c.Nodes), four))
	three.Stop()
	four.Stop()
	for _, lost := range []string{three.ID, four.ID} {
		if status, answer, _ := c.leaveBehind(one, lost); status != http.StatusAccepted {
			t.Fatalf("leave %s behind: %d %s", lost, status, answer)
		}
	}
	c.Restart(one, c.configured(one, nil))

	var overview adminclient.Cluster
	if status, answer := c.operate(one, http.MethodGet, "/v1/codeq/admin/cluster/members", nil, &overview); status != http.StatusOK || overview.Recovery != nil ||
		!slices.Equal(overview.Awaited, []string{two.ID}) || len(overview.Shards[0].Members) != 2 {
		t.Errorf("the members while node-1 waits: %d %s", status, answer)
	}
	for request, body := range map[string]any{
		"DELETE /v1/codeq/admin/cluster/members/" + two.ID: nil, "POST /v1/codeq/admin/cluster/members": memberOf(two), "POST /v1/codeq/admin/cluster/transfer": nil,
	} {
		method, path, _ := strings.Cut(request, " ")
		if status, answer := c.operate(one, method, path, body, nil); status != http.StatusServiceUnavailable || !strings.Contains(answer, "waits until node-2 does the same") {
			t.Errorf("%s while node-1 waits = %d %s", request, status, answer)
		}
	}
	// node-2 has ended by then, so that somebody starts it again. Whoever answers in its
	// place is a node that is not lost.
	if said := awaitEnd(t, two); !says(said, "the cluster has gone on without "+three.ID+", "+four.ID+" after") {
		t.Errorf("node-2 stops: %s", said)
	}
	two.WhileDown(answersAs(two, one.Report().ClusterID))
	if status, answer, _ := c.leaveBehind(one, two.ID); status != http.StatusConflict || !strings.Contains(answer, "it answers at "+two.URL()) {
		t.Errorf("a node that answers is given up: %d %s", status, answer)
	}
	two.WhileDown(node.Unavailable)
	if status, answer, outcome := c.leaveBehind(one, two.ID); status != http.StatusAccepted || !slices.Equal(outcome.Recovery.Stay, []string{one.ID}) {
		t.Fatalf("leave node-2 behind: %d %s", status, answer)
	}
	c.Restart(one, c.configured(one, nil))
	c.waitHeld([]*suite.Member{one}, []*suite.Member{one})
	if status, answer := suite.DoJSON(t, t.Context(), http.MethodGet, one.URL()+"/v1/codeq/tasks/"+kept, "dev-token", nil, nil); status != http.StatusOK {
		t.Errorf("the task of before = %d %s", status, answer)
	}
	c.createTask()
	if overview := c.members(one); len(overview.Awaited) != 0 || len(overview.Shards[0].Members) != 1 {
		t.Errorf("the members afterwards: %+v", overview)
	}
}

// The power returns after one of three nodes was told to go on without the other
// two. Nobody has emptied their directories, so they are a quorum of the cluster
// they know: they have a leader and take writes before the third node is there. It
// keeps what it has, and the two stop as soon as it answers. While it runs they do
// not start at all.
func TestThoseLeftBehindStop(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	left, lost := c.Nodes[0], c.Nodes[1:]
	kept := []string{c.createTask()}
	c.waitHeld([]*suite.Member{left}, c.Nodes)
	for _, n := range lost {
		n.Stop()
	}
	for _, n := range lost {
		if status, answer, _ := c.leaveBehind(left, n.ID); status != http.StatusAccepted {
			t.Fatalf("leave %s behind: %d %s", n.ID, status, answer)
		}
	}
	c.Restart(left, c.configured(left, nil))
	for range 10 {
		kept = append(kept, c.createTask())
	}

	if err := c.TryStart(lost[0], c.configured(lost[0], nil)); err == nil || !says(err.Error(), leftBehind(lost[0].ID, left.ID)) {
		t.Fatalf("a node that was left behind starts next to the one that has gone on: %v", err)
	}

	left.Stop()
	for _, n := range lost {
		c.Start(n, c.configured(n, nil))
	}
	var own struct {
		ID string `json:"id"`
	}
	wait.Until(t, 30*time.Second, "the two that were left behind to take a write", func() bool {
		status, _ := suite.DoJSON(t, t.Context(), http.MethodPost, lost[1].URL()+"/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, &own)
		return status == http.StatusAccepted
	})
	c.Start(left, c.configured(left, nil))
	for _, n := range lost {
		if said := awaitEnd(t, n); !says(said, leftBehind(n.ID, left.ID)) {
			t.Errorf("%s stops: %s", n.ID, said)
		}
	}
	c.expectMembers(left, left)
	holds := func(id string) int {
		status, _ := suite.DoJSON(t, t.Context(), http.MethodGet, left.URL()+"/v1/codeq/tasks/"+id, "dev-token", nil, nil)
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
	c.loseDisk(again, left.URL())
	c.add(left, again)
	c.Restart(again, c.configured(again, nil))
	c.expectMembers(left, left, again)
	c.change(left, http.MethodDelete, "/v1/codeq/admin/cluster/members/"+again.ID+"?force=true", nil)
	c.add(left, again)
	c.expectMembers(left, left, again)
}

// shardCopy is what a node had in one of its shards at some time.
type shardCopy struct{ shard, copied string }

// copyShard keeps a shard of a node that is stopped.
func copyShard(t *testing.T, n *suite.Member, shard int) shardCopy {
	t.Helper()
	c := shardCopy{shard: filepath.Join(n.Dir, fmt.Sprintf("shard%d", shard)), copied: filepath.Join(t.TempDir(), "copy")}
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
func (c *memberCluster) waitHeld(on, among []*suite.Member) {
	c.T.Helper()
	wait.Until(c.T, 30*time.Second, "the stores to hold everything", func() bool {
		for group := range c.shards {
			last := c.view(c.leaderOf(group, among...)).Groups[group].LastIndex
			if slices.ContainsFunc(on, func(n *suite.Member) bool { return c.view(n).Groups[group].AppliedIndex < last }) {
				return false
			}
		}
		return true
	})
}

// leaveBehind asks a node for a forced removal until it gives an answer that is
// final. It gives none before it has heard of no leader for a while.
func (c *memberCluster) leaveBehind(through *suite.Member, id string) (status int, answer string, outcome adminclient.MemberChange) {
	c.T.Helper()
	wait.Until(c.T, 10000000000+30*time.Second, "an answer about "+id, func() bool {
		status, answer = c.operate(through, http.MethodDelete, "/v1/codeq/admin/cluster/members/"+id+"?force=true", nil, &outcome)
		return status != http.StatusServiceUnavailable
	})
	return status, answer, outcome
}

// answersAs is a node that runs, as far as one can see who asks who it is.
func answersAs(n *suite.Member, cluster string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"nodeId":%q,"clusterId":%q}`, n.ID, cluster)
	})
}

// unwrittenRecords counts the audit records that a node could not store.
func unwrittenRecords(n *suite.Member) float64 {
	const name = "codeq_audit_write_failures_total"
	return n.Metrics(name).Total(name, nil)
}
