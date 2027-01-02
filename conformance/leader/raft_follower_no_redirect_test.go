package leader

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// TestRaft_FollowerForwardsInsteadOf307 replaces the former 307 test. It
// verifies that a follower never answers 307 and instead forwards the write
// to the leader's configured HTTP URL (platform ADR-0022 C1.5).
func TestRaft_FollowerForwardsInsteadOf307(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(30 * time.Second)
	// Two nodes are enough to confirm a write, so this one may not have heard of its
	// cluster yet. Until then it refuses requests.
	follower := c.Nodes[c.Others(leader)[0]]
	wait.Until(t, wait.DefaultTimeout, follower.ID+" to be a member", follower.Ready)

	// Send a write to the follower WITHOUT following redirects. Since
	// platform ADR-0022 C1.5 the follower forwards in-process, so the
	// client gets the leader's 202 directly and never a 307.
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 3 * time.Second,
	}
	body := `{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":5}`
	req, _ := http.NewRequest(http.MethodPost, follower.URL()+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST to follower: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected the leader's 202 through the follower, got %d", resp.StatusCode)
	}
	if location := resp.Header.Get("Location"); location != "" {
		t.Fatalf("follower leaked a redirect Location %q", location)
	}
}
