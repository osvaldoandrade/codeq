package server

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

// A cluster that has lost its quorum for good goes on without the lost members once
// an operator has said so (ADR 0023). They can come back with the data they had:
// the power returns, and they start. They know nothing of it and are a quorum of the
// cluster they remember. A member that stays can have missed it as well. So every
// node keeps what its cluster has been through, says it on GET /version and compares
// it with what the others say, when it starts and while it runs.

// eventHistoryAwaited marks the log of a node that waits for others to go on.
const eventHistoryAwaited = "codeq_history_awaited"

// Two looks at what the others say are lookInterval apart. What a node takes that
// was left behind is lost, until it has looked. One that waits for others looks
// after awaitInterval.
const (
	lookInterval  = 5 * time.Second
	awaitInterval = time.Second
)

// clusterHistory is what this node knows about the history of its cluster. awaited
// are the members that stayed and that it has not seen go on.
type clusterHistory struct {
	membership.History
	awaited []string
}

// openHistory makes this node go on with the history that its cluster has. peers
// are what the others say, and groups the settings of the shard groups. None of
// them is open yet: a group that runs takes other members from its leader only.
//
// A node that is being added gets the history with its welcome.
func (rt *pebbleRuntime) openHistory(groups []raftpkg.Config, peers map[string]clusterversion.Report) error {
	h, err := datadir.History(rt.dbs[0].Raw())
	if err == nil {
		h, err = rt.begin(h)
	}
	if err != nil {
		return err
	}
	rt.member.setHistory(h)
	if !rt.joining.Load() {
		if h, err = rt.goOn(h, groups, peers); err != nil {
			return err
		}
		rt.member.setHistory(h)
	}
	outside := rt.joining.Load() || rt.asking.Load() != nil
	for i := range groups {
		groups[i].Since = h.Since()
		groups[i].Waiting = outside || h.Phase == membership.Awaiting
		groups[i].Bootstrap = groups[i].Bootstrap && !outside
	}
	return nil
}

// begin returns the history of a cluster that this node forms with the state of a
// backup, and h for any other start. All groups begin in the same term, and a start
// can be interrupted between two of them. So the history is on disk before the first
// one begins, and holds from then on.
func (rt *pebbleRuntime) begin(h membership.History) (membership.History, error) {
	var captured uint64
	for _, db := range rt.dbs {
		marker, _, err := datadir.ReadMarker(db.Raw())
		if err != nil || marker.Restored == nil {
			return h, err
		}
		captured = max(captured, marker.Restored.Term)
	}
	if !rt.cfg.Raft.Bootstrap {
		return h, nil // this node forms no cluster, and its groups will not open
	}
	h = membership.Begin(time.Now(), captured)
	return h, datadir.KeepHistory(rt.dbs[0].Raw(), h)
}

// goOn returns the history that this node goes on with. When that is a new one, its
// groups go on without the lost members. Once the node has begun with that there is
// no way back, because some of them can have other members already.
func (rt *pebbleRuntime) goOn(h membership.History, groups []raftpkg.Config, peers map[string]clusterversion.Report) (membership.History, error) {
	if h.Phase == membership.Recovering {
		return rt.recoverGroups(h, groups)
	}
	first := rt.dbs[0].Raw()
	told, err := datadir.Recovery(first)
	if err != nil {
		return h, err
	}
	next, void, err := h.Next(membership.Start{
		Own: rt.member.report(), Answers: peers, Told: told, Now: time.Now(),
		Groups: func() ([]membership.Stalled, error) { return rt.storedGroups(groups) },
	})
	if err != nil {
		return h, err
	}
	if void != "" {
		rt.logger.Warn("this node was told to go on without lost members and does not do it: the quorum may not have been lost",
			"event", eventRecoveryVoid, "lost", told.Lost, "reason", void)
		if err := datadir.DropRecovery(first); err != nil {
			return h, err
		}
	}
	if next.Phase != membership.Recovering {
		return next, nil
	}
	if err := datadir.BeginRecovery(first, next); err != nil {
		return h, err
	}
	return rt.recoverGroups(next, groups)
}

// followHistory goes on comparing while this node runs. The look at its start is not
// enough: when the power returns, all nodes start at the same time, and those that
// were left behind can have a leader before the one that has gone on answers.
func (rt *pebbleRuntime) followHistory() {
	if !rt.cfg.Raft.Enabled {
		return
	}
	f := &historyFollower{rt: rt}
	rt.background(func(ctx context.Context) (wait func()) {
		var looks sync.WaitGroup
		looks.Go(func() { f.run(ctx) })
		return looks.Wait
	})
}

// historyFollower remembers what the log says already.
type historyFollower struct {
	rt   *pebbleRuntime
	said string
}

func (f *historyFollower) run(ctx context.Context) {
	for f.look() {
		pause := lookInterval
		if f.rt.member.history().Phase == membership.Awaiting {
			pause = awaitInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// look compares this node with the others once. It returns false when this node has
// to stop: the cluster has gone on without it, or counts on it to start again.
//
// A node that is being added cannot do any harm, because it decides nothing, and
// neither can one that asks whether it was a member before.
func (f *historyFollower) look() bool {
	if f.rt.asking.Load() != nil || f.rt.joining.Load() {
		return true
	}
	own := f.rt.member.report()
	others, _ := f.rt.askPeers()
	missed, err := membership.Missed(own, others)
	if err == nil && len(missed) > 0 {
		err = &membership.OutdatedError{Lost: missed}
	}
	if err != nil {
		f.rt.member.stop(err)
		return false
	}
	if h := f.rt.member.history(); h.Phase == membership.Awaiting {
		f.await(h.History, membership.Unseen(own, others), others)
	}
	return true
}

// await takes part in the groups again once every member that stayed has been seen
// to go on.
func (f *historyFollower) await(h membership.History, unseen []string, others map[string]clusterversion.Report) {
	rt := f.rt
	rt.member.setAwaited(unseen)
	if len(unseen) > 0 {
		f.sayAwaited(h, unseen, others)
		return
	}
	h.Phase = ""
	err := rt.dbs[0].WhileOpen(func(first *pebbledb.DB) error { return datadir.KeepHistory(first, h) })
	for _, group := range rt.raftNodes {
		if err == nil {
			err = group.Arrive()
		}
	}
	if err != nil {
		rt.logger.Warn("this node cannot take part in its cluster yet and tries it again", "event", eventHistoryAwaited, "err", err)
		return
	}
	rt.member.setHistory(h)
	rt.logger.Info("every member that stayed goes on without the lost ones, and this node takes part again",
		"event", eventHistoryAwaited, "stayed", h.Stayed)
}

// sayAwaited writes whom this node waits for, and what those say who answer, each
// time that changes.
func (f *historyFollower) sayAwaited(h membership.History, unseen []string, others map[string]clusterversion.Report) {
	says := map[string]string{}
	for _, other := range others {
		if slices.Contains(unseen, other.NodeID) {
			says[other.NodeID] = fmt.Sprintf("without %q and with %q", other.Losses, other.Stayed)
		}
	}
	if now := fmt.Sprint(unseen, says); now != f.said {
		f.said = now
		f.rt.logger.Warn("this node takes no part before every member that stayed goes on without the same lost ones and with the same others; "+
			"restart them, or give one up as well that does not come back or has missed a change of the members (codeq cluster remove <id> --force)",
			"event", eventHistoryAwaited, "losses", h.Losses, "stayed", h.Stayed, "awaited", unseen, "says", says)
	}
}

// history is what this node knows about the history of its cluster.
func (m *clusterMember) history() clusterHistory { return *m.known.Load() }

// setHistory replaces it. A node that begins to wait has seen nobody yet.
func (m *clusterMember) setHistory(h membership.History) {
	m.known.Store(&clusterHistory{History: h})
	if h.Phase == membership.Awaiting {
		m.setAwaited(membership.Unseen(m.report(), nil))
	}
}

func (m *clusterMember) setAwaited(ids []string) {
	m.known.Store(&clusterHistory{History: m.history().History, awaited: ids})
}

// checkTogether returns an error while this node waits for others to go on.
func (m *clusterMember) checkTogether() error {
	if h := m.history(); h.Phase == membership.Awaiting {
		return &membership.AwaitingError{Nodes: h.awaited}
	}
	return nil
}
