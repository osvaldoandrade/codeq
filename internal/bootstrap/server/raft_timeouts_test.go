package server

import "github.com/osvaldoandrade/codeq/pkg/config"

// steadyTimeouts sets the Raft timeouts for a cluster of several nodes.
//
// All nodes of a test cluster run in this process, so a busy machine holds them up
// together. If that takes longer than the lease, the leader has heard from nobody
// and steps down. A test about something else then gets a 503, or a write with an
// unknown outcome. Half a second, the default of a real cluster, outlasts such a
// pause; 50 ms do not.
//
// The two other timeouts are half of their default. An election takes one to two of
// them, and so many tests wait for one that a full second would make this package
// three quarters of a minute slower. Shorter ones do not pay: a voter writes its
// vote to disk before it answers, and when the votes come too late the election
// starts over.
//
// A node without peers loses its lead to nobody. The tests of one node set 50 ms, so
// that it leads at once.
func steadyTimeouts(cfg *config.RaftConfig) {
	cfg.HeartbeatMS, cfg.ElectionMS, cfg.LeaderLeaseMS = 500, 500, 500
}
