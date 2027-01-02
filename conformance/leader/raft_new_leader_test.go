package leader

import (
	"path/filepath"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// newLeaderSuite is a three-node cluster whose nodes come back over their own stores.
type newLeaderSuite struct {
	nodes []*suite.Voter
	peers map[string]string
	dir   string
}

func startNewLeaderSuite(t *testing.T) *newLeaderSuite {
	t.Helper()
	s := &newLeaderSuite{peers: suite.Peers(t), dir: t.TempDir()}
	for _, id := range []string{"node-1", "node-2", "node-3"} {
		s.nodes = append(s.nodes, s.start(t, id))
	}
	return s
}

// start starts a node over its own store, which outlives a shutdown.
func (s *newLeaderSuite) start(t *testing.T, id string) *suite.Voter {
	t.Helper()
	return suite.StartVoterAt(t, filepath.Join(s.dir, id), id, s.peers, id == "node-1", false)
}

// leader waits until exactly one running node leads and returns it with the
// other running nodes.
func (s *newLeaderSuite) leader(t *testing.T) (*suite.Voter, []*suite.Voter) {
	t.Helper()
	var leader *suite.Voter
	var others []*suite.Voter
	wait.Until(t, wait.DefaultTimeout, "a leader", func() bool {
		leader, others = nil, nil
		for _, n := range s.nodes {
			switch {
			case n.Closed.Load():
			case leader == nil && n.Leads(0):
				leader = n
			default:
				others = append(others, n)
			}
		}
		return leader != nil
	})
	return leader, others
}
