package server

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

// A node that holds nothing of a cluster asks the others whether it was a member
// before (membership.FirstStart). They may ask the same at the same moment, and none
// of them gets an answer before the others listen. So it does not wait with its start:
// its groups are open, no other node can reach them (raft.Config.Waiting), and the
// whole server runs. GET /version says that it is empty, GET /livez answers 200, and
// GET /readyz and the routes for tasks answer 503.

// eventFirstStart marks what the log says about that.
const eventFirstStart = "codeq_first_start"

const (
	// The node asks again after firstAsk, and then after twice the time as before, up
	// to askInterval. A new cluster is there as soon as its nodes have found each other.
	firstAsk    = 100 * time.Millisecond
	askInterval = time.Second
	// The log says whom the node waits for after sayAfter, and then after each
	// sayInterval.
	sayAfter    = 5 * time.Second
	sayInterval = time.Minute
)

// readFirstStart finds out what this node holds, before Raft writes anything into its
// stores.
func (rt *pebbleRuntime) readFirstStart() error {
	held, err := holdsState(rt.dbs)
	if err != nil {
		return err
	}
	rt.member.empty.Store(!held)
	outside := false
	if !held {
		if outside, err = rt.beginEmpty(); err != nil {
			return err
		}
	}
	marked, err := datadir.Joining(rt.dbs[0].Raw(), !held, outside)
	if err != nil {
		return err
	}
	rt.joining.Store(marked && rt.asking.Load() == nil)
	return nil
}

// beginEmpty has a node that holds nothing of a cluster wait to be added when raft.join
// says so, and ask the others otherwise. outside says that no older release may start on
// its directory, which would let it take part at once (datadir.Joining). One with tasks
// from a time without Raft stays open to it: they are nowhere else.
func (rt *pebbleRuntime) beginEmpty() (outside bool, err error) {
	if join := rt.cfg.Raft.Join; len(join) > 0 {
		return true, rt.checkOwnData(join[0])
	}
	rt.warnCannotAsk()
	do, silent := rt.firstStart(nil).Decide()
	if do != membership.Undecided {
		return false, nil
	}
	rt.asking.Store(&membership.UndecidedError{Silent: silent})
	own, err := rt.holdsOwnTasks()
	return !own, err
}

// stayAlone is the start of a node without Raft. It joins nothing, whatever it was to
// do before, and what it stores from here on is all there is.
func (rt *pebbleRuntime) stayAlone() error {
	held, err := holdsState(rt.dbs)
	if err != nil {
		return err
	}
	_, err = datadir.Joining(rt.dbs[0].Raw(), !held, false)
	return err
}

// firstStart is what this node knows when it holds nothing of a cluster and the
// others have given these answers.
func (rt *pebbleRuntime) firstStart(answers map[string]clusterversion.Report) membership.FirstStart {
	others := rt.directory.All()
	delete(others, rt.cfg.Raft.SelfID)
	return membership.FirstStart{
		MayForm: rt.cfg.Raft.Bootstrap,
		Others:  slices.Collect(maps.Keys(others)),
		Answers: answers,
	}
}

// holdsState reports whether one of the stores belongs to a cluster: it has been part of
// a Raft group, or has the state of a backup, with which this node forms one.
func holdsState(stores []*pebblestore.DB) (bool, error) {
	for _, db := range stores {
		if held, err := inGroup(db); held || err != nil {
			return held, err
		}
	}
	return false, nil
}

// checkOwnData refuses to join the cluster of another node with tasks that this one
// has stored without Raft.
func (rt *pebbleRuntime) checkOwnData(by string) error {
	own, err := rt.holdsOwnTasks()
	if err == nil && own {
		err = &membership.OwnDataError{By: by}
	}
	return err
}

// holdsOwnTasks reports whether this node, which holds nothing of a cluster, has stored
// tasks without Raft.
func (rt *pebbleRuntime) holdsOwnTasks() (own bool, err error) {
	for _, db := range rt.dbs {
		err = db.WhileOpen(func(store *pebbledb.DB) (err error) {
			own, err = datadir.HoldsTasks(store)
			return err
		})
		if own || err != nil {
			return own, err
		}
	}
	return false, nil
}

// warnCannotAsk names the nodes that nobody has given this one an HTTP address of.
func (rt *pebbleRuntime) warnCannotAsk() {
	unknown := slices.DeleteFunc(slices.Sorted(maps.Keys(rt.cfg.Raft.Peers)), func(id string) bool {
		return id == rt.cfg.Raft.SelfID || rt.directory.Of(id) != ""
	})
	if len(unknown) == 0 {
		return
	}
	rt.logger.Warn("this node holds nothing of a cluster and cannot ask all others whether it was a member before, because raft.peerHTTPAddrs does not say where they are; "+
		"if it was a member and has lost its data directory, stop it, remove it from the cluster, and start it with raft.join",
		"event", eventFirstStart, "nodes", unknown)
}

// findOut asks the others until this node knows whether it is there for the first
// time, and does what follows from it.
func (rt *pebbleRuntime) findOut() {
	if rt.asking.Load() == nil {
		return
	}
	rt.logger.Info("this node holds nothing of a cluster and asks the others whether it was a member before; it takes part in nothing until it knows",
		"event", eventFirstStart, "asks", rt.asking.Load().Silent)
	f := &firstStart{rt: rt, sayAt: time.Now().Add(sayAfter)}
	rt.background(func(ctx context.Context) (wait func()) {
		var asks sync.WaitGroup
		asks.Go(func() { f.run(ctx) })
		return asks.Wait
	})
}

// firstStart is a node that asks the others.
type firstStart struct {
	rt *pebbleRuntime
	// sayAt is when the log says next whom the node waits for.
	sayAt time.Time
}

func (f *firstStart) run(ctx context.Context) {
	for pause := firstAsk; ; pause = min(2*pause, askInterval) {
		again, err := f.ask()
		if err != nil {
			f.rt.member.stop(err)
			return
		}
		if !again {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// ask asks the others once. It returns false when this node knows what it is. An
// error means that it cannot go on: a start that ends in the middle goes on with the
// next one, because a node that holds something of a cluster does not ask.
func (f *firstStart) ask() (again bool, err error) {
	rt := f.rt
	answers, failed := rt.askPeers()
	if own := rt.member.membership.ID(); own != "" {
		if err := rt.checkCluster(own, answers); err != nil {
			return false, err
		}
	}
	do, from := rt.firstStart(answers).Decide()
	if do == membership.FormsCluster || do == membership.IsFounder {
		// The mark goes before the node gets anything. With a part of the state and
		// the mark, the next start would take it for one that is being added.
		//
		// If the process dies right after this, its directory is that of a node that
		// has never started. This release asks again then. An older one takes part at
		// once, and nothing is lost by it: every other node has just said that it holds
		// nothing, or is at version 0.
		if err := rt.dbs[0].WhileOpen(datadir.Joined); err != nil {
			return false, err
		}
	}
	switch do {
	case membership.FormsCluster:
		return false, rt.formCluster()
	case membership.IsFounder:
		rt.logger.Info("another node has formed the cluster just now, and this one is among its first members", "event", eventFirstStart, "members", from)
		return false, rt.takePart()
	case membership.WaitsToBeAdded:
		return false, rt.waitToBeAdded(from, answers)
	default:
		rt.asking.Store(&membership.UndecidedError{Silent: from})
		f.say(time.Now(), failed)
		return true, nil
	}
}

// say writes whom this node waits for, now and then. failed has the reasons of those
// that could not be asked.
func (f *firstStart) say(now time.Time, failed map[string]error) {
	if now.Before(f.sayAt) {
		return
	}
	f.sayAt = now.Add(sayInterval)
	asking := f.rt.asking.Load()
	causes := make(map[string]string, len(asking.Silent))
	for _, id := range asking.Silent {
		causes[id] = "it runs without raft.enabled"
		if err := failed[id]; err != nil {
			causes[id] = err.Error()
		}
	}
	f.rt.logger.Warn(asking.Error(), "event", eventFirstStart, "causes", causes)
}

// formCluster makes this node and the others in raft.peers the first members of a new
// cluster.
func (rt *pebbleRuntime) formCluster() error {
	for _, group := range rt.raftNodes {
		if err := group.Form(); err != nil {
			return err
		}
	}
	rt.logger.Info("no other node holds anything of a cluster, so this one has formed a new one",
		"event", eventFirstStart, "members", slices.Sorted(maps.Keys(rt.cfg.Raft.Peers)))
	return rt.takePart()
}

// takePart makes this node a member like any other.
func (rt *pebbleRuntime) takePart() error {
	for _, group := range rt.raftNodes {
		if err := group.Arrive(); err != nil {
			return err
		}
	}
	rt.asking.Store(nil)
	return nil
}

// waitToBeAdded makes this node one that joins a cluster, as raft.join does. Its
// directory has had the mark for that since it began to ask.
func (rt *pebbleRuntime) waitToBeAdded(formed []string, answers map[string]clusterversion.Report) error {
	if err := rt.checkOwnData(formed[0]); err != nil {
		return err
	}
	if err := rt.checkJoin(answers); err != nil {
		return err
	}
	rt.joining.Store(true)
	rt.asking.Store(nil)
	rt.logger.Warn("the cluster was formed before, and this node holds nothing of it: it has lost its data directory, or nobody has added it yet. "+
		"It takes part in nothing and serves no requests until it is added; if it was a member, it has to be removed before that",
		"event", eventFirstStart, "members", formed, "add", rt.addCommand())
	return nil
}
