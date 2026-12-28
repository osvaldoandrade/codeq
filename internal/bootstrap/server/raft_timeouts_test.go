package server

import "github.com/osvaldoandrade/codeq/pkg/config"

// steadyTimeouts sets the Raft timeouts for a cluster of several nodes.
//
// All nodes of a test cluster run in this process, so a busy machine holds them up
// together. If that takes longer than the lease, the leader has heard from nobody
// and steps down. A test about something else then gets a 503, or a write with an
// unknown outcome. In CI the process has stood still for 0.7 seconds, and half a
// second is the lease of a real cluster. So the lease is as long here as the two other
// timeouts allow, which have their defaults.
//
// Shorter ones do not pay: the votes have to come in within one timeout, or the
// election starts over, and a busy machine has needed more than 300 ms for that.
//
// A node without peers loses its lead to nobody. The tests of one node set 50 ms, so
// that it leads at once.
func steadyTimeouts(cfg *config.RaftConfig) {
	cfg.HeartbeatMS, cfg.ElectionMS, cfg.LeaderLeaseMS = 1000, 1000, 1000
}

// lastingLead configures a node for a test that has no election in its plot. Such a test
// counts on the leader that it has found or chosen, and some of them for many seconds:
// what a leader cannot finish, like the record of a backup, stays unfinished for good.
// A cluster takes about three seconds longer to start with it, because its first
// election often comes to nothing: the others do not know yet that they are members.
func lastingLead(cfg *config.Config) {
	cfg.Raft.HeartbeatMS, cfg.Raft.ElectionMS, cfg.Raft.LeaderLeaseMS = 3000, 3000, 3000
}
