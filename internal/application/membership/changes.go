package membership

import (
	"context"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	core "github.com/osvaldoandrade/codeq/internal/core/membership"
)

// eventWithoutAudit marks the log of a node that has moved the leadership and
// found nobody to keep the audit record of that.
const eventWithoutAudit = "codeq_transfer_without_audit_record"

// Add makes a node a voting member of every group. by is who asks for it, and
// within how long the new member may take to catch up. The node waits for it
// already, started with raft.join.
//
// It is checked first. Then it becomes a member of every group, without a vote
// that a quorum could depend on, and gets the log. When it holds the state of
// all of them it gets its vote in one after the other. If anything stops the
// operation, the same request goes on from there, on this node or on another
// that leads by then, and Remove takes the node out again.
func (s *Service) Add(ctx context.Context, m core.Member, by string, within time.Duration) (core.Outcome, error) {
	m = m.Normalized()
	if err := m.Validate(); err != nil {
		return core.Outcome{}, err
	}
	entry := audit.FromContext(ctx)
	entry.Target(m.ID)
	entry.Text(audit.DetailRaftAddr, m.RaftAddr)
	c := change{event: eventAdded, done: "a node is a member of the cluster now", member: m.ID, by: by}
	return s.run(ctx, within, c, func(ctx context.Context, o *operation) (core.Outcome, error) {
		addrs, err := o.addresses(m)
		if err != nil {
			return core.Outcome{}, err
		}
		groups, err := o.admit(ctx, m, addrs)
		if err != nil {
			return core.Outcome{}, err
		}
		if err := o.record(ctx, m, groups[0]); err != nil {
			return core.Outcome{}, err
		}
		learn := func(g core.Group) (core.Next, error) { return g.ToLearn(m.ID, addrs[g.Number]) }
		if err := o.everywhere(ctx, core.Step{Action: core.Learn, ID: m.ID}, learn); err != nil {
			return core.Outcome{}, err
		}
		if err := o.awaitState(ctx, m); err != nil {
			return core.Outcome{}, err
		}
		promote := func(g core.Group) (core.Next, error) { return g.ToPromote(m.ID) }
		if err := o.everywhere(ctx, core.Step{Action: core.Promote, ID: m.ID}, promote); err != nil {
			return core.Outcome{}, err
		}
		return o.outcome(m.ID), nil
	})
}

// addresses returns the Raft address a member has in each group.
func (o *operation) addresses(m core.Member) ([]string, error) {
	addrs := make([]string, o.Groups.Count())
	for i := range addrs {
		var err error
		if addrs[i], err = o.AddressIn(m.RaftAddr, i); err != nil {
			return nil, &core.InvalidMemberError{Field: "raftAddr", Problem: err.Error()}
		}
	}
	return addrs, nil
}

// admit asks a node who it is and decides whether it can join, before anything
// changes. The first question goes out without the credentials of the caller:
// only the right node gets those.
func (o *operation) admit(ctx context.Context, m core.Member, addrs []string) ([]core.Group, error) {
	if err := m.CheckSetting(o.Groups.Self(), o.Configured(m.ID)); err != nil {
		return nil, err
	}
	report, err := o.Nodes.Version(ctx, m.HTTPAddr)
	if err != nil {
		return nil, &core.UnreachableError{ID: m.ID, Addr: m.HTTPAddr, Cause: err}
	}
	if err := m.CheckVersion(o.cluster, o.DataFormat, report); err != nil {
		return nil, err
	}
	node, err := o.Nodes.View(ctx, m.HTTPAddr)
	if err != nil {
		return nil, &core.UnreachableError{ID: m.ID, Addr: m.HTTPAddr, Cause: err}
	}
	groups, err := o.lookAtAll(ctx, core.Step{Action: core.Learn, ID: m.ID})
	if err != nil {
		return nil, err
	}
	if err := m.CheckNode(o.clusterOf(groups), node, func(group int) string { return addrs[group] }); err != nil {
		return nil, err
	}
	for i, g := range groups {
		if err := g.CheckJoin(m.ID, addrs[i]); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

// clusterOf returns the cluster with its groups as their leaders see them.
func (o *operation) clusterOf(groups []core.Group) core.Node {
	h := o.Groups.History()
	return core.Node{Cluster: o.cluster.ID, Began: h.Began, Losses: h.Losses, Groups: groups}
}

// record writes the record of the new member. It comes first, so that every
// node knows where to reach the member by the time it can lead. The new one knows
// the others only from the records, so they get theirs too: those that have none,
// and those that the settings give another address by now.
func (o *operation) record(ctx context.Context, m core.Member, first core.Group) error {
	records, err := o.Records()
	if err != nil {
		return err
	}
	for _, server := range first.Servers {
		known := core.Member{ID: server.ID, RaftAddr: server.RaftAddr, HTTPAddr: o.Address(server.ID)}.Normalized()
		if server.ID == m.ID || records[server.ID] == known {
			continue
		}
		if err := o.vouch(ctx, known); err != nil {
			o.Logger.WarnContext(ctx, "a member gets no new record, so the new member may not find it when it leads; add it again, with its HTTP address, once it answers",
				"event", eventWithoutRecord, "member", known.ID, "err", err)
			continue
		}
		if err := o.put(ctx, known); err != nil {
			return err
		}
	}
	if records[m.ID] == m {
		return nil
	}
	o.touch(ctx, 0)
	return o.put(ctx, m)
}

// vouch checks that a member answers at the HTTP address this node knows. Nobody
// checks a record again after it is written.
func (o *operation) vouch(ctx context.Context, m core.Member) error {
	if err := m.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	report, err := o.Nodes.Version(ctx, m.HTTPAddr)
	if err != nil {
		return err
	}
	return m.CheckVersion(o.cluster, o.DataFormat, report)
}

func (o *operation) put(ctx context.Context, m core.Member) error {
	return o.insist(ctx, func() (bool, error) {
		err := o.lead.Put(ctx, m)
		return err == nil, err
	})
}

// awaitState waits until the new member holds what every group had when it
// began to wait, and keeps up with the leaders. It tells the member what that
// is. Before that the member takes no part in the groups, and once it has got that
// far it knows itself that it has the state of the cluster.
func (o *operation) awaitState(ctx context.Context, m core.Member) error {
	began, err := o.lookAtAll(ctx, core.Step{Action: core.Learn, ID: m.ID})
	if err != nil {
		return err
	}
	welcome := core.NewWelcome(o.clusterOf(began))
	return o.insist(ctx, func() (bool, error) {
		// The leaders first: what they have by then the member may have later.
		leaders, err := o.leading(ctx)
		if err != nil {
			return false, err
		}
		node, err := o.Nodes.Welcome(ctx, m.HTTPAddr, welcome)
		if err != nil {
			return false, &core.UnreachableError{ID: m.ID, Addr: m.HTTPAddr, Cause: err}
		}
		err = m.CheckState(leaders, node, welcome)
		return err == nil, err
	})
}

// Remove takes a node out of every group. by is who asks for it. A node that
// is no member is no error, so the request can be repeated.
//
// It refuses to take away a vote that the group needs, which force lowers to
// what is needed after the removal. A node that leads a group hands the
// leadership over first. If the operation stops half way, the same request goes
// on from there, and Add puts the node back.
func (s *Service) Remove(ctx context.Context, id, by string, force bool) (core.Outcome, error) {
	audit.FromContext(ctx).Flag(audit.DetailForce, force)
	c := change{event: eventRemoved, done: "a node is no member of the cluster any more", member: id, by: by}
	return s.run(ctx, ChangeTimeout, c, func(ctx context.Context, o *operation) (core.Outcome, error) {
		self := o.Groups.Self()
		if id == self {
			return o.handOver(ctx, force)
		}
		demotion := core.Step{Action: core.Demote, ID: id}
		if _, err := o.mayLeave(ctx, id, force, demotion); err != nil {
			return core.Outcome{}, err
		}
		demote := func(g core.Group) (core.Next, error) { return g.ToDemote(id, force, self) }
		if err := o.everywhere(ctx, demotion, demote); err != nil {
			return core.Outcome{}, err
		}
		remove := func(g core.Group) (core.Next, error) { return g.ToRemove(id, force, self) }
		if err := o.everywhere(ctx, core.Step{Action: core.Remove, ID: id}, remove); err != nil {
			return core.Outcome{}, err
		}
		if err := o.forget(ctx, id); err != nil {
			return core.Outcome{}, err
		}
		return o.outcome(id), nil
	})
}

// mayLeave decides whether every group can go on without a member, before any of
// them loses it. purpose says what the look at the groups has to show.
func (o *operation) mayLeave(ctx context.Context, id string, force bool, purpose core.Step) ([]core.Group, error) {
	groups, err := o.lookAtAll(ctx, purpose)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if err := g.CheckRemoval(id, force); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

// forget deletes the record of a node. It comes last: a member that still leads
// a group has to be found.
func (o *operation) forget(ctx context.Context, id string) error {
	records, err := o.Records()
	if err != nil {
		return err
	}
	if _, found := records[id]; !found {
		return nil
	}
	o.touch(ctx, 0)
	return o.insist(ctx, func() (bool, error) {
		err := o.lead.Delete(ctx, id)
		return err == nil, err
	})
}

// handOver removes this node itself. It cannot see that through: the one who
// decides leads the first group. So it hands that leadership over, and the node
// that has it then removes this one.
func (o *operation) handOver(ctx context.Context, force bool) (core.Outcome, error) {
	self := o.Groups.Self()
	// Anybody could be the successor, so the look has to show everybody.
	groups, err := o.mayLeave(ctx, self, force, core.Step{Action: core.Transfer})
	if err != nil {
		return core.Outcome{}, err
	}
	to, err := core.Successor(groups, self)
	if err != nil {
		return core.Outcome{}, err
	}
	transfer := func(g core.Group) (core.Next, error) { return g.ToTransfer(to) }
	if err := o.settle(ctx, 0, core.Step{Action: core.Transfer, ID: to}, transfer); err != nil {
		return core.Outcome{}, err
	}
	addr := o.Address(to)
	if addr == "" {
		return core.Outcome{}, unfinished(&core.HandedOverError{To: to})
	}
	outcome, err := o.Nodes.Remove(ctx, addr, self, force)
	switch {
	case err == nil:
		audit.FromContext(ctx).HandedOn()
	case passes(ctx, err):
		err = unfinished(err)
	}
	return outcome, err
}

// Transfer hands the leadership of every group to one member, or to the one
// that suits best when to is empty. by is who asks for it. The first group comes
// last, because its leader directs the others.
func (s *Service) Transfer(ctx context.Context, to, by string) (core.Outcome, error) {
	audit.FromContext(ctx).Target(to)
	c := change{event: eventTransferred, done: "the leadership of the cluster was transferred", member: to, by: by}
	return s.run(ctx, ChangeTimeout, c, func(ctx context.Context, o *operation) (core.Outcome, error) {
		to, err := o.target(ctx, to)
		if err != nil {
			return core.Outcome{}, err
		}
		audit.FromContext(ctx).Target(to)
		transfer := func(g core.Group) (core.Next, error) { return g.ToTransfer(to) }
		for i := o.Groups.Count() - 1; i >= 0; i-- {
			if err := o.settle(ctx, i, core.Step{Action: core.Transfer, ID: to}, transfer); err != nil {
				return core.Outcome{}, err
			}
		}
		if to != o.Groups.Self() {
			o.handOnRecord(ctx, to)
		}
		return o.outcome(to), nil
	})
}

// handOnRecord has the node that leads every group now keep the audit record of
// the transfer. The transfer is done, whatever comes of this. When that node does
// not take the record, the log of this one has it.
func (o *operation) handOnRecord(ctx context.Context, to string) {
	done := core.Transferred{Cluster: o.cluster.ID, Groups: len(o.changed)}
	if err := o.Nodes.Transferred(ctx, o.Address(to), done); err != nil {
		o.Logger.WarnContext(ctx, "the new leader has not taken the audit record of the transfer", "event", eventWithoutAudit, "member", to, "err", err)
		return
	}
	audit.FromContext(ctx).HandedOn()
}

// Transferred keeps the audit record of a transfer to this node, for the node that
// has carried it out.
func (s *Service) Transferred(ctx context.Context, t core.Transferred) (core.Outcome, error) {
	if err := t.Check(s.Cluster().ID, s.Groups.Count()); err != nil {
		return core.Outcome{}, err
	}
	entry := audit.FromContext(ctx)
	entry.Target(s.Groups.Self())
	entry.Count(audit.DetailGroups, t.Groups)
	return core.Outcome{ID: s.Groups.Self(), Groups: s.Groups.Count(), Changed: true}, nil
}

// target returns the member that is to lead every group. It is the one that was
// asked for, if that can, or the one that suits best when nobody was.
func (o *operation) target(ctx context.Context, to string) (string, error) {
	groups, err := o.lookAtAll(ctx, core.Step{Action: core.Transfer, ID: to})
	if err != nil {
		return "", err
	}
	if to == "" {
		return core.Successor(groups, o.Groups.Self())
	}
	for _, g := range groups {
		if err := g.CheckTarget(to); err != nil {
			return "", err
		}
	}
	return to, nil
}
