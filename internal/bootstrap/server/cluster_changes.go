package server

import (
	"context"
	"errors"
	"slices"
	"sync"

	pebbledb "github.com/cockroachdb/pebble"

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	clusterhttp "github.com/osvaldoandrade/codeq/internal/server/http/cluster"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// membershipVersion is the cluster version from which on every member knows the
// member records and the routes that change them.
const membershipVersion clusterversion.Version = 3

// memberRecords returns an error while the cluster is below that version.
func (rt *pebbleRuntime) memberRecords() error {
	if at := rt.gate.Version(); at < membershipVersion {
		return domain.ErrFeatureUnavailable.Withf("changing the members of a running cluster needs cluster version %d and the cluster is at %d; "+
			"it rises by itself once every node runs a build that supports it", membershipVersion, at)
	}
	return nil
}

// newMembersService builds what changes the members of the cluster while it
// runs. Its requests to other nodes take the way of a forwarded one.
func (rt *pebbleRuntime) newMembersService(forward *leaderforward.Forwarder) *membersapp.Service {
	store := pebblestore.NewMemberStore(rt.dbs[0])
	return membersapp.NewService(membersapp.Config{
		Groups:     shardGroups{rt: rt, store: store},
		Nodes:      clusterhttp.Nodes{Call: forward.Call, Report: rt.peers.At},
		Records:    store.All,
		Address:    rt.directory.Of,
		Configured: rt.directory.Configured,
		AddressIn:  rt.raftAddrIn,
		Cluster: func() clusterversion.State {
			return clusterversion.State{ID: rt.member.membership.ID(), Version: rt.gate.Version()}
		},
		Feature: rt.memberRecords,
		Turn:    rt.turn,
		Logger:  rt.logger,
	})
}

var errNoRoomForPorts = errors.New("must be the address of the first shard group and leave room for the ports of the others after it")

// raftAddrIn returns the Raft address of a node in a group from the one it has
// in the first group. It is the same for all of them when they share a listener.
func (rt *pebbleRuntime) raftAddrIn(raftAddr string, group int) (string, error) {
	if rt.mux != nil {
		return raftAddr, nil
	}
	addr, err := bindAddrForShard(raftAddr, group)
	if err != nil {
		return "", errNoRoomForPorts
	}
	return addr, nil
}

// shardGroups are the Raft groups of this node for the service that changes
// their members.
type shardGroups struct {
	rt    *pebbleRuntime
	store *pebblestore.MemberStore
}

// Self returns the ID of this node.
func (g shardGroups) Self() string { return g.rt.cfg.Raft.SelfID }

// Count returns how many groups there are.
func (g shardGroups) Count() int { return len(g.rt.raftNodes) }

// Losses returns the members that the cluster has gone on without.
func (g shardGroups) Losses() []string { return g.rt.member.history().Losses }

// Leader returns who leads a group as far as this node knows, or "".
func (g shardGroups) Leader(group int) string {
	node := g.rt.raftNodes[group]
	if node.IsLeader() {
		return g.Self() // LeaderInfo names it a moment later
	}
	id, _ := node.LeaderInfo()
	return id
}

// View returns the part of this node in every group.
func (g shardGroups) View(ctx context.Context) (membership.Node, error) {
	node := membership.Node{
		ID: g.Self(), Cluster: g.rt.member.membership.ID(), Losses: g.Losses(), Joining: g.rt.joining.Load(),
		Groups: make([]membership.Group, g.Count()),
	}
	var asked sync.WaitGroup
	errs := make([]error, g.Count())
	for i, group := range g.rt.raftNodes {
		asked.Go(func() { node.Groups[i], errs[i] = group.Group(ctx, i) })
	}
	asked.Wait()
	if err := errors.Join(errs...); err != nil {
		return membership.Node{}, err
	}
	return node, nil
}

// Take does one step in a group that this node leads.
func (g shardGroups) Take(ctx context.Context, group int, step membership.Step) (membership.Group, error) {
	return g.rt.raftNodes[group].Take(ctx, group, step)
}

// Admit lets this node get the log of every group, from the leader of the term in
// the welcome on. What it gets is from the history of the cluster, so it keeps that
// first.
func (g shardGroups) Admit(w membership.Welcome) error {
	if !slices.Equal(w.Losses, g.Losses()) {
		h := membership.History{Losses: w.Losses}
		if err := g.rt.dbs[0].WhileOpen(func(first *pebbledb.DB) error { return datadir.KeepHistory(first, h) }); err != nil {
			return err
		}
		g.rt.member.setHistory(h)
	}
	for i, group := range g.rt.raftNodes {
		group.Admit(w.Terms[i])
	}
	return nil
}

// Arrived says that this node holds the state of the cluster it joins. From here
// on it takes part in elections, and serves requests when it has a vote.
func (g shardGroups) Arrived() error {
	for _, db := range g.rt.dbs[1:] {
		if err := db.WhileOpen(datadir.Sync); err != nil {
			return err
		}
	}
	if err := g.rt.dbs[0].WhileOpen(datadir.Joined); err != nil {
		return err
	}
	for _, group := range g.rt.raftNodes {
		if err := group.Arrive(); err != nil {
			return err
		}
	}
	g.rt.joining.Store(false)
	g.rt.logger.Info("this node holds the state of the cluster it joins", "event", eventMemberStanding)
	return nil
}

// Lead returns the leadership of the first group, if this node has it.
func (g shardGroups) Lead(ctx context.Context) (membersapp.Lead, error) {
	epoch, err := g.store.Leadership(ctx)
	if err != nil {
		return nil, err
	}
	return firstLead{group: g.rt.raftNodes[0], store: g.store, epoch: epoch}, nil
}

// firstLead is one leadership of the first shard group. Its epoch is the term,
// so another leadership of the same node is not this one.
type firstLead struct {
	group *raftpkg.DB
	store *pebblestore.MemberStore
	epoch uint64
}

// Confirm has a quorum confirm that the leadership has not ended.
func (l firstLead) Confirm(ctx context.Context) error {
	if err := l.group.VerifyReadiness(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &membership.LeadLostError{}
	}
	if l.group.LeadershipEpoch() != l.epoch {
		return &membership.LeadLostError{}
	}
	return nil
}

// Put stores the record of a member.
func (l firstLead) Put(ctx context.Context, m membership.Member) error {
	if err := l.lasts(ctx); err != nil {
		return err
	}
	return l.store.Put(ctx, m)
}

// Delete removes the record of a member.
func (l firstLead) Delete(ctx context.Context, id string) error {
	if err := l.lasts(ctx); err != nil {
		return err
	}
	return l.store.Delete(ctx, id)
}

// lasts returns an error once the leadership has ended.
func (l firstLead) lasts(ctx context.Context) error {
	epoch, err := l.store.Leadership(ctx)
	if err == nil && epoch != l.epoch {
		err = &membership.LeadLostError{}
	}
	return err
}

// readJoining finds out whether this node still has to get the state of the
// cluster it joins, before Raft writes anything into its stores.
func (rt *pebbleRuntime) readJoining() error {
	stores := make([]*pebbledb.DB, len(rt.dbs))
	for i, db := range rt.dbs {
		stores[i] = db.Raw()
	}
	joining, err := datadir.Joining(stores, len(rt.cfg.Raft.Join) > 0)
	if err != nil {
		return err
	}
	rt.joining.Store(joining)
	return nil
}
