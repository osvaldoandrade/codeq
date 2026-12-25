package raft

import (
	"context"
	"errors"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// Group returns the group as this node sees it. number is the shard. The leader
// adds what it knows about the other members; for a member that has not answered
// it since it was elected it waits a moment.
func (d *DB) Group(ctx context.Context, number int) (membership.Group, error) {
	if d.IsLeader() {
		survey, err := d.Survey(ctx, 0, nil)
		if err == nil {
			return d.surveyed(number, 0, survey), nil
		}
		if ctx.Err() != nil {
			return membership.Group{}, notWritten(ctx.Err())
		}
		// It does not lead any more, and knows what any member knows.
	}
	members, err := d.Configuration()
	if err != nil {
		return membership.Group{}, err
	}
	g := d.unsurveyed(number)
	for _, m := range members {
		g.Servers = append(g.Servers, membership.Server{ID: m.ID, RaftAddr: m.Addr, Voter: m.Voter})
	}
	return g, nil
}

// unsurveyed returns what this node knows about the group without its members.
func (d *DB) unsurveyed(number int) membership.Group {
	leader, _ := d.LeaderInfo()
	if d.IsLeader() {
		leader = d.cfg.SelfID // before LeaderInfo names it
	}
	p := d.Progress()
	return membership.Group{
		Number: number, Leader: leader, Address: d.AdvertiseAddr(),
		Term: p.Term, LastIndex: p.LastIndex, AppliedIndex: p.AppliedIndex, Servers: []membership.Server{},
	}
}

// surveyed returns the group as its leader has found it after a fence, or
// without one when fence is zero.
func (d *DB) surveyed(number int, fence uint64, survey Survey) membership.Group {
	g := d.unsurveyed(number)
	g.Leader, g.LastIndex, g.Fence = d.cfg.SelfID, survey.LastIndex, fence
	for _, m := range survey.Members {
		s := membership.Server{ID: m.ID, RaftAddr: m.Addr, Voter: m.Voter, Answers: m.Answers, LastLog: m.LastLog}
		if !m.LastContact.IsZero() {
			ago := time.Since(m.LastContact).Milliseconds()
			s.LastContactMs = &ago
		}
		g.Servers = append(g.Servers, s)
	}
	return g
}

// Take does one step with the members of the group, on the node that leads it,
// and returns the group after it. A step the group does not take is a
// membership.NotTakenError. Every other failure is an ApplyError, as for a
// write.
func (d *DB) Take(ctx context.Context, number int, step membership.Step) (membership.Group, error) {
	if step.Action == membership.Fence {
		return d.fence(ctx, number, step)
	}
	var err error
	switch id, addr := step.ID, step.RaftAddr; step.Action {
	case membership.Learn:
		_, err = d.AddNonvoter(ctx, id, addr, step.After)
	case membership.Promote:
		_, err = d.AddVoter(ctx, id, addr, step.After)
	case membership.Demote:
		_, err = d.DemoteVoter(ctx, id, step.After)
	case membership.Remove:
		_, err = d.RemoveServer(ctx, id, step.After)
	case membership.Transfer:
		err = d.TransferLeadership(ctx, id)
	default:
		return membership.Group{}, step.Validate()
	}
	if err != nil {
		return membership.Group{}, notTaken(number, err)
	}
	return d.Group(ctx, number)
}

// fence writes the members into the log again and looks at them, for as long as
// the step it prepares cannot be decided.
func (d *DB) fence(ctx context.Context, number int, step membership.Step) (membership.Group, error) {
	entry, err := d.FenceConfiguration(ctx)
	if err != nil {
		return membership.Group{}, notTaken(number, err)
	}
	survey, err := d.Survey(ctx, entry, func(s Survey) bool { return d.surveyed(number, entry, s).Settled(step) })
	if err != nil {
		if ctx.Err() != nil {
			err = notWritten(ctx.Err())
		}
		return membership.Group{}, err
	}
	return d.surveyed(number, entry, survey), nil
}

// notTaken tells a step that Raft has decided against from one that this node
// could not make.
func notTaken(number int, err error) error {
	var (
		refused *ChangeRefusedError
		noVoter *NotVoterError
		lost    *TransferError
	)
	if errors.As(err, &refused) || errors.As(err, &noVoter) || errors.As(err, &lost) {
		return &membership.NotTakenError{Group: number, Cause: err}
	}
	return err
}
