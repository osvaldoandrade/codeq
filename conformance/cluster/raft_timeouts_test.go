package cluster

import (
	"github.com/osvaldoandrade/codeq/conformance/node"
)

// lastingLead configures a node for a test that has no election in its plot. Such a test
// counts on the leader that it has found or chosen, and some of them for many seconds:
// what a leader cannot finish, like the record of a backup, stays unfinished for good.
// A cluster takes about three seconds longer to start with it, because its first
// election often comes to nothing: the others do not know yet that they are members.
func lastingLead(cfg *node.Settings) {
	cfg.Raft.HeartbeatMS, cfg.Raft.ElectionMS, cfg.Raft.LeaderLeaseMS = 3000, 3000, 3000
}
