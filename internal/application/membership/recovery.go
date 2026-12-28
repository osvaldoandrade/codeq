package membership

import (
	"context"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	core "github.com/osvaldoandrade/codeq/internal/core/membership"
)

// eventRecoveryPlanned marks the log of a node that will go on without members.
const eventRecoveryPlanned = "codeq_quorum_recovery_planned"

// RemoveLost is Remove for a cluster that has lost its quorum for good. No
// leader is left who could take a member out, and without a quorum a group gets
// other members only while it does not run. So the node that is asked remembers
// to go on without the lost member when it starts the next time.
//
// planned is false while there is a leader, or may be one again: then Remove is
// the way. by is who asks for it.
func (s *Service) RemoveLost(ctx context.Context, id, by string) (outcome core.Outcome, planned bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, ChangeTimeout)
	defer cancel()
	if groups, err := s.lostQuorum(); err != nil || groups == nil {
		return core.Outcome{}, false, err
	}
	if err := s.Turn.Take(ctx); err != nil {
		return core.Outcome{}, false, &core.BusyError{}
	}
	defer s.Turn.End()
	// There may be a leader again after the wait.
	groups, err := s.lostQuorum()
	if err != nil || groups == nil {
		return core.Outcome{}, false, err
	}
	outcome, err = s.leaveBehind(ctx, id, by, groups)
	return outcome, err == nil, err
}

// lostQuorum returns what this node knows about the groups when their quorum is
// lost, and nil when it is not.
func (s *Service) lostQuorum() ([]core.Stalled, error) {
	groups, err := s.Groups.Stalled()
	if err != nil || !core.LostQuorum(groups) {
		return nil, err
	}
	return groups, nil
}

// leaveBehind adds a member to those that this node goes on without.
func (s *Service) leaveBehind(ctx context.Context, id, by string, groups []core.Stalled) (core.Outcome, error) {
	entry := audit.FromContext(ctx)
	entry.Flag(audit.DetailForce, true)
	earlier, err := s.Groups.Recovery()
	if err != nil {
		return core.Outcome{}, err
	}
	next, changed, err := earlier.Without(id, s.Groups.Self(), groups, time.Now())
	if err != nil {
		return core.Outcome{}, err
	}
	outcome := core.Outcome{ID: id, Groups: s.Groups.Count(), Changed: changed}
	if !changed {
		entry.Unchanged()
	}
	if !next.Leaves(id) {
		return outcome, nil
	}
	if err := s.gone(ctx, id); err != nil {
		return core.Outcome{}, err
	}
	if err := s.Groups.Plan(next); err != nil {
		return core.Outcome{}, err
	}
	entry.Flag(audit.DetailPlanned, true)
	outcome.Recovery = s.toCome(next, groups)
	s.Logger.WarnContext(ctx, "the quorum is lost; this node goes on without the lost members when it starts the next time",
		"event", eventRecoveryPlanned, "lost", next.Lost, "stay", outcome.Recovery.Stay, "by", by)
	return outcome, nil
}

// gone returns an error when a node that is said to be lost answers. Nobody can
// ask one whose address is not known.
func (s *Service) gone(ctx context.Context, id string) error {
	addr := s.Address(id)
	if addr == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	if report, err := s.Nodes.Version(ctx, addr); err == nil {
		return core.CheckLost(id, addr, s.Cluster().ID, report)
	}
	return nil // no answer is what a lost node gives
}

// planned returns the recovery that waits for the next start of this node, or
// nil.
func (s *Service) planned() (*core.Planned, error) {
	plan, err := s.Groups.Recovery()
	if err != nil || len(plan.Lost) == 0 {
		return nil, err
	}
	groups, err := s.Groups.Stalled()
	if err != nil || plan.Void(core.Ends(groups), time.Now()) != "" {
		return nil, err
	}
	return s.toCome(plan, groups), nil
}

func (s *Service) toCome(plan core.Recovery, groups []core.Stalled) *core.Planned {
	return &core.Planned{Restart: s.Groups.Self(), Lost: plan.Lost, Stay: core.Staying(groups, plan.Lost)}
}
