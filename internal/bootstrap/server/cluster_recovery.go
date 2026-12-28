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

// recoverGroups makes every group go on with the members that stay. A start that
// ends before the last one does is followed by one that goes through all of them
// again.
func (rt *pebbleRuntime) recoverGroups(h membership.History, groups []raftpkg.Config) (membership.History, error) {
	stored, err := rt.storedGroups(groups)
	if err != nil {
		return h, err
	}
	for i, group := range groups {
		if err := raftpkg.Recover(group, rt.dbs[i].Writer(), stored[i].Only(h.Stayed)); err != nil {
			return h, fmt.Errorf("raft shard %d: %w", i, err)
		}
	}
	h = h.Recovered()
	if err := datadir.KeepHistory(rt.dbs[0].Raw(), h); err != nil {
		return h, err
	}
	rt.logger.Warn("this node goes on without the members that are lost for good; never start one of them again with the data it had",
		"event", eventQuorumRecovered, "losses", h.Losses, "stayed", h.Stayed, "shards", len(groups))
	return h, nil
}

// storedGroups returns what the stores hold of every group.
func (rt *pebbleRuntime) storedGroups(groups []raftpkg.Config) ([]membership.Stalled, error) {
	stored := make([]membership.Stalled, len(groups))
	for i, cfg := range groups {
		var err error
		if stored[i], err = raftpkg.Stored(cfg, rt.dbs[i].Writer()); err != nil {
			return nil, fmt.Errorf("raft shard %d: %w", i, err)
		}
	}
	return stored, nil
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

// Recovery returns what this node was told to do with its groups when it starts the
// next time.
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
