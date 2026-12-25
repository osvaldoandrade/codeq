package server

import (
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

// The log names what became of a planned recovery (ADR 0023).
const (
	eventQuorumRecovered = "codeq_quorum_recovered"
	eventRecoveryVoid    = "codeq_quorum_recovery_void"
)

// recoverGroups makes this node go on without members that are lost for good,
// when an operator has told it so while the quorum was gone. groups are the
// settings of the shard groups, and none of them is open yet: a group that runs
// takes such a change from its leader only.
//
// The plan is dropped once every group has the change. A start that ends before
// that leaves it, and the next one begins again.
func (rt *pebbleRuntime) recoverGroups(groups []raftpkg.Config) error {
	first := rt.dbs[0].Raw()
	plan, err := datadir.Recovery(first)
	if err != nil || len(plan.Lost) == 0 {
		return err
	}
	ends, err := rt.logEnds(groups)
	if err != nil {
		return err
	}
	if reason := rt.quorumBack(plan, ends); reason != "" {
		rt.logger.Warn("this node was told to go on without lost members and does not do it: the quorum was not lost",
			"event", eventRecoveryVoid, "lost", plan.Lost, "reason", reason)
		return datadir.EndRecovery(first)
	}
	for i, group := range plan.Groups {
		if err := raftpkg.Recover(groups[i], rt.dbs[i].Writer(), group.Servers); err != nil {
			return fmt.Errorf("raft shard %d: %w", i, err)
		}
	}
	rt.logger.Warn("this node goes on without the members that are lost for good; never start one of them again with the data it had",
		"event", eventQuorumRecovered, "lost", plan.Lost, "shards", len(groups))
	return datadir.EndRecovery(first)
}

// logEnds returns the last entry of every group.
func (rt *pebbleRuntime) logEnds(groups []raftpkg.Config) ([]membership.Entry, error) {
	ends := make([]membership.Entry, len(groups))
	for i, cfg := range groups {
		var err error
		if ends[i], err = raftpkg.LastEntry(cfg, rt.dbs[i].Writer()); err != nil {
			return nil, fmt.Errorf("raft shard %d: %w", i, err)
		}
	}
	return ends, nil
}

// quorumBack returns what shows that the quorum was not lost after all, or "".
// The groups can have had a leader since the recovery was planned, and a member
// that was given up can be there again.
func (rt *pebbleRuntime) quorumBack(plan membership.Recovery, ends []membership.Entry) string {
	if !plan.Fits(ends) {
		return "a leader has written to the log since"
	}
	for _, peer := range rt.askPeers() {
		if !plan.Leaves(peer.peer) {
			continue
		}
		if err := membership.CheckLost(peer.peer, rt.directory.Of(peer.peer), peer.Report); err != nil {
			return err.Error()
		}
	}
	return ""
}

// Stalled returns what this node knows about every group when it hears no
// leader.
func (g shardGroups) Stalled() ([]membership.Stalled, error) {
	groups := make([]membership.Stalled, g.Count())
	for i, group := range g.rt.raftNodes {
		var err error
		if groups[i], err = group.Stalled(); err != nil {
			return nil, fmt.Errorf("raft shard %d: %w", i, err)
		}
	}
	return groups, nil
}

// Recovery returns what this node does with its groups when it starts the next
// time.
func (g shardGroups) Recovery() (plan membership.Recovery, err error) {
	err = g.rt.dbs[0].WhileOpen(func(first *pebbledb.DB) (err error) {
		plan, err = datadir.Recovery(first)
		return err
	})
	return plan, err
}

// Plan replaces it.
func (g shardGroups) Plan(r membership.Recovery) error {
	return g.rt.dbs[0].WhileOpen(func(first *pebbledb.DB) error { return datadir.PlanRecovery(first, r) })
}
