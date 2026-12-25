package raft

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The steps of an add and a remove, taken one after the other as an operation
// does: each one on the fence of a look at the group.
func TestTheLeaderTakesTheStepsOfAnOperation(t *testing.T) {
	const shard = 3
	voters := startVoters(t, 3, false)
	ctx := testContext(t)
	added := newcomer(t, voters, "n4")
	take := func(step membership.Step) membership.Group {
		t.Helper()
		leader := leaderOf(t, voters)
		g, err := leader.Take(ctx, shard, membership.Step{Action: membership.Fence, For: step.Action, ID: step.ID})
		if err != nil || g.Fence == 0 || g.Number != shard || g.Leader != leader.SelfID() || !g.Settled(membership.Step{For: step.Action, ID: step.ID}) {
			t.Fatalf("the look before %s: %+v, %v", step.Action, g, err)
		}
		step.After = g.Fence
		if g, err = leader.Take(ctx, shard, step); err != nil {
			t.Fatalf("%s: %v", step.Action, err)
		}
		// The same step again was decided on a configuration that is gone.
		var late *membership.NotTakenError
		if step.Action != membership.Transfer {
			if _, err := leader.Take(ctx, shard, step); !errors.As(err, &late) || late.Group != shard || domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code {
				t.Fatalf("%s a second time: %v, want it not taken", step.Action, err)
			}
		}
		return g
	}

	for _, tc := range []struct {
		step membership.Step
		want membership.Standing
	}{
		{membership.Step{Action: membership.Learn, ID: "n4", RaftAddr: added.cfg.BindAddr}, membership.NonVoter},
		{membership.Step{Action: membership.Promote, ID: "n4", RaftAddr: added.cfg.BindAddr}, membership.Voter},
		{membership.Step{Action: membership.Demote, ID: "n4"}, membership.NonVoter},
		{membership.Step{Action: membership.Remove, ID: "n4"}, membership.Removed},
	} {
		if got := take(tc.step).Standing("n4"); got != tc.want {
			t.Fatalf("after %s n4 is %s, want %s", tc.step.Action, got, tc.want)
		}
	}

	was := leaderOf(t, voters)
	next := voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != was })]
	if g := take(membership.Step{Action: membership.Transfer, ID: next.SelfID()}); g.Leader != next.SelfID() {
		t.Fatalf("after the transfer %s leads, want %s", g.Leader, next.SelfID())
	}
	// It knows who the members are, and not how they are.
	g, err := was.Group(ctx, shard)
	if err != nil || len(g.Servers) != 3 || g.Leader != next.SelfID() || g.Address != was.cfg.BindAddr || g.Fence != 0 {
		t.Fatalf("a follower reports %+v, %v", g, err)
	}
	for _, s := range g.Servers {
		if s.Answers || s.LastContactMs != nil || s.LastLog != 0 {
			t.Errorf("a follower reports how %s is: %+v", s.ID, s)
		}
	}
	if _, err := was.Take(ctx, shard, membership.Step{Action: membership.Fence}); !errors.Is(err, ErrNotLeader) || domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code {
		t.Errorf("a step on a follower: %v, want ErrNotLeader", err)
	}
	var lost *membership.NotTakenError
	if _, err := next.Take(ctx, shard, membership.Step{Action: membership.Transfer, ID: "n9"}); !errors.As(err, &lost) {
		t.Errorf("a transfer to a stranger: %v, want it not taken", err)
	}
	var invalid *membership.InvalidMemberError
	if _, err := next.Take(ctx, shard, membership.Step{Action: "destroy", ID: "n1"}); !errors.As(err, &invalid) {
		t.Errorf("an action nobody knows: %v", err)
	}
}

// A member that is down holds up a look only when the step depends on it. An
// operation looks at every group several times, so it would take a window for
// each of them.
func TestALookWaitsOnlyForTheMembersItNeeds(t *testing.T) {
	voters := startVoters(t, 3, false)
	leader, ctx := leaderOf(t, voters), testContext(t)
	others := slices.DeleteFunc(slices.Clone(voters), func(v *raftVoter) bool { return v == leader })
	down, up := others[0], others[1]
	down.stop(t)
	window := leader.cfg.answerWindow()

	look := func(action membership.Action, id string) (g membership.Group, took time.Duration) {
		t.Helper()
		began := time.Now()
		g, err := leader.Take(ctx, 0, membership.Step{Action: membership.Fence, For: action, ID: id})
		if err != nil {
			t.Fatalf("the look before %s %s: %v", action, id, err)
		}
		return g, time.Since(began)
	}
	for action, id := range map[membership.Action]string{
		membership.Learn: "n4", membership.Demote: down.cfg.SelfID, membership.Remove: down.cfg.SelfID, membership.Transfer: up.SelfID(),
	} {
		if _, took := look(action, id); took >= window {
			t.Errorf("the look before %s %s took %s while a member that does not matter is down", action, id, took)
		}
	}
	// To demote the one that is up needs the other.
	g, took := look(membership.Demote, up.SelfID())
	var risk *membership.QuorumError
	if err := g.CheckRemoval(up.SelfID(), false); took < window || !errors.As(err, &risk) {
		t.Errorf("the look before a demotion that needs a member that is down took %s and says %v", took, err)
	}
	// Whoever has left does not wait to the end.
	left, cancel := context.WithTimeout(ctx, window/4)
	defer cancel()
	if _, err := leader.Take(left, 0, membership.Step{Action: membership.Fence, For: membership.Transfer, ID: down.cfg.SelfID}); domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code {
		t.Errorf("a look whose caller has left: %v", err)
	}
	if _, err := leader.Group(left, 0); err != nil && domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code {
		t.Errorf("a report whose caller has left: %v", err)
	}
}
