package membership

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	core "github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The events of the log.
const (
	eventAdded         = "codeq_member_added"
	eventRemoved       = "codeq_member_removed"
	eventTransferred   = "codeq_leadership_transferred"
	eventUnfinished    = "codeq_member_change_unfinished"
	eventWithoutRecord = "codeq_member_without_record"
)

// operation is one change of the members or of the leadership, on the node that
// leads the first group.
type operation struct {
	*Service
	lead    Lead
	cluster clusterversion.State
	// changed has the groups in which the operation has changed something.
	changed map[int]bool
}

// touch notes that the operation changes something in a group. It comes before
// the change, which may have been made although it seems to fail.
func (o *operation) touch(ctx context.Context, group int) {
	if !o.changed[group] {
		o.changed[group] = true
		audit.FromContext(ctx).Count(audit.DetailGroups, 1)
	}
}

// change is what the log says about an operation.
type change struct {
	event, done string
	member, by  string
}

// run carries out one operation, and writes to the log what became of it. The
// audit trail has the entry of the request (audit.FromContext).
func (s *Service) run(ctx context.Context, within time.Duration, c change, do func(ctx context.Context, o *operation) (core.Outcome, error)) (core.Outcome, error) {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	if err := s.Turn.Take(ctx); err != nil {
		return core.Outcome{}, &core.BusyError{}
	}
	defer s.Turn.End()
	lead, err := s.Groups.Lead(ctx)
	if err != nil {
		if ctx.Err() != nil {
			err = &core.UnfinishedError{Cause: err}
		}
		return core.Outcome{}, err
	}
	if err := s.Available(); err != nil {
		return core.Outcome{}, err
	}
	o := &operation{Service: s, lead: lead, cluster: s.Cluster(), changed: map[int]bool{}}
	outcome, err := do(ctx, o)
	switch {
	case err != nil && len(o.changed) > 0:
		s.Logger.WarnContext(ctx, "a change of the members of the cluster is not finished; repeat it", "event", eventUnfinished,
			"change", c.event, "member", c.member, "by", c.by, "err", err)
	case err == nil && outcome.Changed:
		s.Logger.InfoContext(ctx, c.done, "event", c.event, "member", outcome.ID, "groups", outcome.Groups, "by", c.by)
	case err == nil:
		audit.FromContext(ctx).Unchanged()
	}
	return outcome, err
}

// outcome is the result of an operation that every group has.
func (o *operation) outcome(id string) core.Outcome {
	return core.Outcome{ID: id, Groups: o.Groups.Count(), Changed: len(o.changed) > 0}
}

// insist repeats something until it is done or fails for a reason that does not
// pass by itself. It gives up when the time of the operation is over, and when
// this node is not the one that decides any more.
func (o *operation) insist(ctx context.Context, try func() (done bool, err error)) error {
	for {
		done, err := try()
		switch {
		case err == nil && done:
			return nil
		case err == nil:
			continue
		case !passes(ctx, err):
			return err
		}
		select {
		case <-ctx.Done():
			return unfinished(err)
		case <-time.After(o.Poll):
		}
		if lost := o.lead.Confirm(ctx); lost != nil && ctx.Err() == nil {
			return unfinished(lost)
		}
	}
}

// passes reports whether the reason of an error can go away by itself: a group
// elects a leader, a node starts again, a member catches up. A change without a
// known outcome is one of them, because the next look at the group shows what
// became of it.
func passes(ctx context.Context, err error) bool {
	switch domain.CodeOf(err) {
	case domain.ErrLeaderUnavailable.Code, domain.ErrMemberNotReady.Code, domain.ErrOutcomeUnknown.Code:
		return true
	case domain.ErrInternal.Code:
		return ctx.Err() != nil
	default:
		return false
	}
}

// unfinished is the error of an operation that has given up. A member that has
// not caught up says so itself.
func unfinished(err error) error {
	if errors.Is(err, domain.ErrMemberNotReady) {
		return err
	}
	return &core.UnfinishedError{Cause: err}
}

// next returns the step on the way to where an operation wants a group.
type next func(g core.Group) (core.Next, error)

// everywhere brings every group to where next wants it, one after the other.
func (o *operation) everywhere(ctx context.Context, purpose core.Step, next next) error {
	for group := range o.Groups.Count() {
		if err := o.settle(ctx, group, purpose, next); err != nil {
			return err
		}
	}
	return nil
}

// settle brings one group to where next wants it.
func (o *operation) settle(ctx context.Context, group int, purpose core.Step, next next) error {
	return o.insist(ctx, func() (bool, error) {
		g, err := o.look(ctx, group, purpose)
		if err != nil {
			return false, err
		}
		step, err := next(g)
		if err != nil {
			return false, err
		}
		if step.Done() {
			return true, nil
		}
		step.After = g.Fence
		o.touch(ctx, group)
		if _, err := o.take(ctx, group, step.Step); err != nil {
			return false, err
		}
		return !step.Again, nil
	})
}

// look fences a group and returns it. The leadership is confirmed after the
// fence and not before: another node that decides by now has not looked at the
// group yet, or its fence refuses what is decided from this look.
func (o *operation) look(ctx context.Context, group int, purpose core.Step) (core.Group, error) {
	g, err := o.take(ctx, group, core.Step{Action: core.Fence, For: purpose.Action, ID: purpose.ID})
	if err != nil {
		return core.Group{}, err
	}
	return g, o.lead.Confirm(ctx)
}

// lookAtAll looks at every group at once. Every operation begins with it, before
// it changes anything: it can still refuse then, and what an earlier node has
// decided does not take effect in any group from here on.
func (o *operation) lookAtAll(ctx context.Context, purpose core.Step) ([]core.Group, error) {
	groups := make([]core.Group, o.Groups.Count())
	errs := make([]error, len(groups))
	var looks sync.WaitGroup
	for i := range groups {
		looks.Go(func() {
			errs[i] = o.insist(ctx, func() (bool, error) {
				g, err := o.look(ctx, i, purpose)
				groups[i] = g
				return err == nil, err
			})
		})
	}
	looks.Wait()
	return groups, errors.Join(errs...)
}

// take has the leader of a group do one step, on this node or on another.
func (o *operation) take(ctx context.Context, group int, step core.Step) (core.Group, error) {
	step.Cluster = o.cluster.ID
	addr, err := o.leaderAddr(group)
	switch {
	case err != nil:
		return core.Group{}, err
	case addr == "":
		return o.Groups.Take(ctx, group, step)
	default:
		return o.Nodes.Take(ctx, addr, group, step)
	}
}

// leaderAddr returns where to reach the node that leads a group. It is empty
// when that is this node.
func (o *operation) leaderAddr(group int) (string, error) {
	leader := o.Groups.Leader(group)
	switch leader {
	case "":
		return "", &core.NoLeaderError{Group: group}
	case o.Groups.Self():
		return "", nil
	}
	addr := o.Address(leader)
	if addr == "" {
		return "", &core.NoAddressError{ID: leader, Group: group}
	}
	return addr, nil
}

// leading returns every group as the node that leads it reports it now, without
// writing anything. A node that was the leader a moment ago is no measure for a new
// member, least of all when it has lost its data since.
func (o *operation) leading(ctx context.Context) ([]core.Group, error) {
	groups, views := make([]core.Group, o.Groups.Count()), map[string]core.Node{}
	for i := range groups {
		addr, err := o.leaderAddr(i)
		if err != nil {
			return nil, err
		}
		view, asked := views[addr]
		if !asked {
			if view, err = o.view(ctx, addr); err != nil {
				return nil, err
			}
			views[addr] = view
		}
		if i >= len(view.Groups) || view.Groups[i].Leader != view.ID {
			return nil, &core.NoLeaderError{Group: i}
		}
		groups[i] = view.Groups[i]
	}
	return groups, nil
}

// view returns the report of the node at an address of leaderAddr.
func (o *operation) view(ctx context.Context, addr string) (core.Node, error) {
	if addr == "" {
		return o.Groups.View(ctx)
	}
	return o.Nodes.View(ctx, addr)
}
