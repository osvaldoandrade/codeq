package server

import (
	"cmp"
	"context"
	"sync"
	"time"

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// startGathering has this node hand the shards that it leads to the leader of the
// first one, so that one node leads them all. raft.keepLeadersTogether turns it off.
// after is zero for membership.GatherAfter.
func (rt *pebbleRuntime) startGathering(after time.Duration) {
	if !rt.cfg.Raft.Enabled || len(rt.raftNodes) < 2 || !rt.cfg.Raft.LeadersTogether() {
		return
	}
	rt.startHandoverSeries(membersapp.LeadersApart)
	gatherer := membersapp.NewGatherer(rt.handover(), shardGroups{rt: rt}.Leadership, cmp.Or(after, membership.GatherAfter))
	rt.background(func(ctx context.Context) (wait func()) {
		var looks sync.WaitGroup
		looks.Go(func() { gatherer.Run(ctx) })
		return looks.Wait
	})
}
