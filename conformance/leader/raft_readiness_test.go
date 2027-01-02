package leader

import (
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

func TestRaftReadinessRequiresRealQuorumWhileHTTPRemainsLive(t *testing.T) {
	node.Parallel(t)
	peers := suite.Peers(t)
	nodes := []*suite.Voter{suite.StartRaftNode(t, "node-1", peers, true), suite.StartRaftNode(t, "node-2", peers, false), suite.StartRaftNode(t, "node-3", peers, false)}
	leader, _ := suite.WaitForLeader(t, nodes, wait.DefaultTimeout)
	response, err := http.Get(leader.URL() + "/readyz/raft")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("healthy actual quorum status=%d", response.StatusCode)
	}
	for _, n := range nodes {
		if n != leader {
			if err := n.Shutdown(); err != nil {
				t.Fatal(err)
			}
		}
	}
	wait.Until(t, wait.DefaultTimeout, "the leader without quorum to report not ready", func() bool {
		probe, err := http.Get(leader.URL() + "/readyz/raft")
		if err != nil {
			t.Fatal(err)
		}
		_ = probe.Body.Close()
		return probe.StatusCode == http.StatusServiceUnavailable
	})
	response, err = http.Get(leader.URL() + "/livez")
	if err != nil {
		t.Fatal("HTTP listener disappeared", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the leader without quorum is not live: %d", response.StatusCode)
	}
}
