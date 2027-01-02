package cluster

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// allWell is the answer of /readyz on a node that is a member and follows its leaders.
const allWell = `{"status":"ok","checks":[{"name":"storage","status":"ok"},{"name":"membership","status":"ok"},{"name":"raft","status":"ok"},{"name":"replication","status":"ok"}]}`

// Why a node does not serve, as its /readyz says.
const (
	notAdded     = "this node belongs to no cluster and waits to be added to one; if it was a member before, it has to be removed first"
	notContacted = "this node belongs to no cluster yet: the node that forms the cluster has not contacted it; one that is to join a cluster starts with raft.join"
	noVote       = "this node has no vote in its cluster: it is being added and has not caught up yet, or it is being removed"
	wasRemoved   = "this node is not a member of its cluster: it was removed, and what it stores is out of date"
)

// stillAsks is the reason of a node that does not know yet whether it was a member before.
func stillAsks(silent ...string) string {
	return "this node holds nothing of a cluster and asks the others whether it was a member before; still without an answer: " + strings.Join(silent, ", ")
}

// awaits is the reason of a node that has gone on without lost members before others did.
func awaits(others ...string) string {
	return "this node has gone on without the members that were lost for good and waits until " + strings.Join(others, ", ") + " does the same"
}

// leftBehind is what a node says at its end when the cluster has gone on without it.
func leftBehind(id, by string) string { return by + " has gone on without " + id + " after" }

// check is one part of the answer of /readyz.
type check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// checks returns what /readyz says about each part of a node.
func checks(body string) []check {
	var report struct {
		Checks []check `json:"checks"`
	}
	_ = json.Unmarshal([]byte(body), &report)
	return report.Checks
}

// unfit returns why a node says that it is no member of its cluster, and "" when it is one.
func unfit(t *testing.T, n *suite.Member) string {
	t.Helper()
	_, body := suite.HealthGet(t, n.URL(), "/readyz")
	for _, part := range checks(body) {
		if part.Name == "membership" && part.Status != "ok" {
			return part.Reason
		}
	}
	return ""
}

// waitNoMember polls /readyz until it says that a node is no member for a reason, and
// knows a leader or not. Whether the node has the log as well does not matter.
func waitNoMember(t *testing.T, baseURL string, reason string, leader bool) {
	t.Helper()
	want := []check{{Name: "storage", Status: "ok"}, {Name: "membership", Status: "failed", Reason: reason}, {Name: "raft", Status: "failed"}}
	if leader {
		want[2].Status = "ok"
	}
	var status int
	var body string
	if !wait.Poll(wait.DefaultTimeout, func() bool {
		status, body = suite.HealthGet(t, baseURL, "/readyz")
		got := checks(body)
		return status == http.StatusServiceUnavailable && len(got) == 4 && slices.Equal(got[:3], want)
	}) {
		t.Fatalf("GET /readyz = %d %s, want %+v", status, body, want)
	}
}

// view is what a node tells an operator about its part in every group.
type view struct {
	Began     uint64      `json:"began"`
	Joining   bool        `json:"joining"`
	Undecided bool        `json:"undecided"`
	Groups    []groupView `json:"groups"`
}

type groupView struct {
	Term         uint64 `json:"term"`
	LastIndex    uint64 `json:"lastIndex"`
	AppliedIndex uint64 `json:"appliedIndex"`
}

// view asks a node for it.
func (c *memberCluster) view(n *suite.Member) (v view) {
	c.T.Helper()
	if status, answer := c.operate(n, http.MethodGet, "/v1/codeq/admin/cluster/node", nil, &v); status != http.StatusOK || len(v.Groups) != c.shards {
		c.T.Fatalf("what %s says about itself: %d %s", n.ID, status, answer)
	}
	return v
}

// leads reports whether a node leads one of its groups.
func leads(n *suite.Member) bool { return shardsLed(n) > 0 }

// shardsLed counts the shards that a node leads.
func shardsLed(n *suite.Member) (count int) {
	for _, g := range n.Status().Groups {
		if g.IsLeader {
			count++
		}
	}
	return count
}

// leadsEvery reports whether a node leads every group that it has.
func leadsEvery(n *suite.Member) bool {
	groups := n.Status().Groups
	return len(groups) > 0 && shardsLed(n) == len(groups)
}

// awaitEnd waits until a node ends by itself, and returns what it said last.
func awaitEnd(t *testing.T, n *suite.Member) string {
	t.Helper()
	if !wait.Poll(wait.DefaultTimeout, func() bool { return !n.Running() }) {
		t.Fatalf("%s goes on, and says %q", n.ID, unfit(t, n))
	}
	if status := n.Wait(); status == 0 {
		t.Errorf("%s ends as if somebody had asked it to", n.ID)
	}
	return n.Log()
}

// foreign is what a node says whose directory belongs to one cluster and that is configured
// into another.
func foreign(own, other string) []string {
	return []string{fmt.Sprintf("the data directory belongs to cluster %s and ", own), fmt.Sprintf(" is cluster %s: ", other)}
}

// says reports whether a text has all of these parts.
func says(text string, parts ...string) bool {
	return !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(text, part) })
}

// auditPage is a page of the audit trail.
type auditPage struct {
	Records []adminclient.AuditRecord `json:"records"`
}
