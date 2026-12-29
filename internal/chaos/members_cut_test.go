//go:build chaos && unix

package chaos

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// An operator changes the members while the cluster is cut in two, on the side
// that has the majority and on the other, and the cut ends in the middle of the
// change. The cluster has to refuse what would cost it its quorum, has to finish
// or give up what it began, and has to be whole again afterwards.

// TestChaos_MembersAcrossACut runs the changes on a cluster with one shard.
func TestChaos_MembersAcrossACut(t *testing.T) {
	runScenario(t, membersAcrossACut)
}

// TestChaos_MembersAcrossACutShards runs them with three shards. Each shard has a
// Raft group of its own, so a change of the members is three changes, of which
// some may be made when the cut comes and some not.
func TestChaos_MembersAcrossACutShards(t *testing.T) {
	runPlan(t, plan{cluster: clusterSpec{shards: 3}, schedules: scheduleCommands, ordered: true, fanout: true, nemesis: membersAcrossACut})
}

func membersAcrossACut(s *scenario) {
	if !s.pauseUnderOneLeader() {
		return
	}
	for round := 0; s.running(); round++ {
		leader := s.leader()
		if leader == "" {
			return
		}
		follower := s.pick(s.cluster.Others(leader))
		var ok bool
		switch round % 3 {
		case 0:
			ok = s.removalThatCostsTheQuorum(follower, s.cluster.Others(follower))
		case 1:
			ok = s.replaceAcrossTheCut(follower, s.cluster.Others(follower))
		default:
			ok = s.removalThroughTheOldLeader(leader, follower)
		}
		if !ok {
			return
		}
		s.dwell(500*time.Millisecond, 1500*time.Millisecond)
	}
}

// cutOff cuts a node off from the others and waits until they have a leader.
func (s *scenario) cutOff(node string, rest []string) (target string, ok bool) {
	target = node + " | " + strings.Join(rest, ",")
	return target, s.inject("partition", target, true, func() error {
		s.cluster.Partition([]string{node}, rest)
		_, err := s.cluster.WaitLeaderAmong(rest, s.electionBound())
		return err
	}) && s.settle("partition "+target)
}

// electionBound is how long the nodes that are left may take to have one leader
// for everything. With several shards they elect a leader for each and then move
// them to one node, which they begin ten seconds after the last election.
func (s *scenario) electionBound() time.Duration {
	if s.cluster.shards > 1 {
		return gatherTimeout
	}
	return *flagRecovery
}

// removalThatCostsTheQuorum asks the two nodes that are left of a cut to remove
// one of them. Of the two voters that would remain, one cannot be reached, so
// the cluster could decide nothing any more. It has to refuse.
func (s *scenario) removalThatCostsTheQuorum(away string, rest []string) bool {
	target, ok := s.cutOff(away, rest)
	if !ok {
		return false
	}
	victim := s.pick(rest)
	if !s.inject("remove-refused", victim, true, func() error {
		err := s.api.RemoveNeededMember(victim, rest)
		if refused := (*refusedChange)(nil); errors.As(err, &refused) {
			s.t.Logf("the cluster keeps %s while %s cannot be reached: %v", victim, away, err)
			return nil
		}
		if err == nil {
			return fmt.Errorf("the cluster removed %s while %s was cut off: of the two voters that are left it reaches one", victim, away)
		}
		return err
	}) || !s.settle("remove-refused "+victim) {
		return false
	}
	return s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) && s.settle("heal "+target) && s.expectEveryNodeToVote()
}

// replaceAcrossTheCut replaces a node that is cut off: the others remove it,
// its machine comes back empty behind the cut, and they are asked to add it
// while they cannot reach it. The cut ends in the middle of that.
func (s *scenario) replaceAcrossTheCut(node string, rest []string) bool {
	target, ok := s.cutOff(node, rest)
	if !ok {
		return false
	}
	if !s.inject("remove", node, true, func() error { return s.api.RemoveMember(node, rest) }) || !s.settle("remove "+node) {
		return false
	}
	finished := s.finishedSoFar()
	if !s.inject("kill", node, true, func() error { return s.cluster.Kill(node) }) ||
		!s.inject("start-empty", node, true, func() error { return s.cluster.StartEmpty(node, s.cluster.joins(node)...) }) {
		return false
	}
	added, operator := make(chan error, 1), s.api.session()
	defer operator.close()
	go func() { added <- operator.AddMember(node, rest) }()
	// The add cannot get on: the new node hears nothing.
	s.dwell(1*time.Second, 3*time.Second)
	if !s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) || !s.settle("heal "+target) {
		return false
	}
	if !s.inject("add", node, true, func() error { return <-added }) || !s.settle("add "+node) {
		return false
	}
	return s.awaitCaughtUp(node, finished) && s.expectEveryNodeToVote()
}

// removalThroughTheOldLeader cuts the leader off and asks it, and nobody else,
// to remove a follower. It cannot: the others have elected one of themselves.
// The cut ends while the request is under way. Whatever came of the request,
// the cluster has to say so, and the follower is put back if it was removed.
func (s *scenario) removalThroughTheOldLeader(leader, follower string) bool {
	rest := s.cluster.Others(leader)
	target, ok := s.cutOff(leader, rest)
	if !ok {
		return false
	}
	removed, operator := make(chan error, 1), s.api.session()
	defer operator.close()
	go func() { removed <- operator.RemoveMember(follower, []string{leader}) }()
	s.dwell(1*time.Second, 3*time.Second)
	if !s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) || !s.settle("heal "+target) {
		return false
	}
	var err error
	if !s.inject("remove-through-old-leader", follower, true, func() error {
		err = <-removed
		if refused := (*refusedChange)(nil); err != nil && !errors.As(err, &refused) {
			return err
		}
		return nil
	}) || !s.settle("remove-through-old-leader "+follower) {
		return false
	}
	if err != nil {
		s.t.Logf("%s stays: %v", follower, err)
		return s.expectEveryNodeToVote()
	}
	// It was removed after all, once the old leader could pass the request on.
	finished, others := s.finishedSoFar(), s.cluster.Others(follower)
	if !s.inject("kill", follower, true, func() error { return s.cluster.Kill(follower) }) ||
		!s.inject("start-empty", follower, true, func() error { return s.cluster.StartEmpty(follower, s.cluster.joins(follower)...) }) ||
		!s.inject("add", follower, true, func() error { return s.api.AddMember(follower, others) }) || !s.settle("add "+follower) {
		return false
	}
	return s.awaitCaughtUp(follower, finished) && s.expectEveryNodeToVote()
}
