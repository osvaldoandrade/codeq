package leader

import (
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// TestRaft_Mux_WildcardBindAdvertisesOwnPeerAddress runs the production
// shape: every voter binds the wildcard Raft address and reaches its peers
// by their own names. Each voter must announce its own peer address. Before
// the fix every voter announced the shared listener address ("[::]:7000" in
// production), hashicorp/raft took competing candidates for one and granted
// a second vote in the same term, and one term could elect two leaders.
func TestRaft_Mux_WildcardBindAdvertisesOwnPeerAddress(t *testing.T) {
	node.Parallel(t)
	const numShards = 2
	ids, peers := []string{"node-1", "node-2", "node-3"}, suite.Peers(t)
	nodes := make([]*suite.Voter, len(ids))
	for i := len(ids) - 1; i >= 0; i-- {
		nodes[i] = startMuxRaftNodeBound(t, ids[i], strings.TrimPrefix(peers[ids[i]], "127.0.0.1"), peers, numShards, i == 0)
	}
	t.Cleanup(func() {
		for _, n := range nodes {
			_ = n.Shutdown()
		}
	})

	wait.Until(t, 15*time.Second, "voters to agree on one leader per shard", func() bool {
		agreed := true
		for shard := 0; shard < numShards && agreed; shard++ {
			leader := ""
			for _, n := range nodes {
				st := suite.GetStatus(t, n.URL())
				if len(st.Groups) != numShards || !st.Groups[shard].HasLeader {
					agreed = false
					break
				}
				if leader == "" {
					leader = st.Groups[shard].LeaderID
				} else if st.Groups[shard].LeaderID != leader {
					agreed = false
					break
				}
			}
		}
		return agreed
	})

	for _, n := range nodes {
		st := suite.GetStatus(t, n.URL())
		for _, g := range st.Groups {
			want := peers[g.LeaderID]
			if want == "" {
				t.Fatalf("%s shard %d: unknown leader %q", n.ID, g.ShardIdx, g.LeaderID)
			}
			if g.LeaderAddr != want {
				t.Fatalf("%s shard %d records leader %s at %q, want its own peer address %q",
					n.ID, g.ShardIdx, g.LeaderID, g.LeaderAddr, want)
			}
		}
	}
}
