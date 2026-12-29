package raft

import (
	"context"
	"errors"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A member counts for a confirmation only with a request that left after the
// confirmation began, in the leadership that asks.
func TestContactsTellARequestSentAfterFromOneSentBefore(t *testing.T) {
	const member = hraft.ServerID("n2")
	var c contacts
	early := c.sending(7)
	after := c.now()
	if c.acceptedAfter(7, member, after) {
		t.Fatal("a member that has answered nothing counts")
	}
	c.answered(7, member, 0, early, true)
	if c.acceptedAfter(7, member, after) {
		t.Fatal("the answer to a request that left before counts")
	}
	refused := c.sending(7)
	c.answered(7, member, 0, refused, false)
	if c.acceptedAfter(7, member, after) {
		t.Fatal("an answer that names a later term counts")
	}
	late := c.sending(7)
	c.answered(7, member, 0, late, true)
	if !c.acceptedAfter(7, member, after) {
		t.Fatal("the answer to a request that left afterwards does not count")
	}
	// Two requests to one member can be answered in the other order.
	c.answered(7, member, 0, early, true)
	if !c.acceptedAfter(7, member, after) {
		t.Fatal("an earlier answer that arrives late takes the later one back")
	}
	if c.acceptedAfter(6, member, after) || c.acceptedAfter(8, member, after) {
		t.Fatal("an answer counts for another leadership")
	}
	// The numbers go on in the next leadership, and its members start anew.
	if next := c.sending(8); next <= late {
		t.Fatalf("request %d of the next leadership is not above %d", next, late)
	}
	if c.acceptedAfter(8, member, 0) {
		t.Fatal("an answer of the leadership before counts for the next")
	}
}

func isNotWritten(err error) bool {
	return errors.Is(err, domain.ErrLeaderUnavailable) && !errors.Is(err, domain.ErrOutcomeUnknown)
}

func TestALeaderIsConfirmedByAMajority(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 3)
	leader := leaderOf(t, voters)
	ctx := testContext(t)
	if leader.SoleVoter() {
		t.Fatal("one of three voters takes itself for the only one")
	}
	for range 3 {
		if err := leader.ConfirmLeadership(ctx); err != nil {
			t.Fatalf("the leader of a healthy group: %v", err)
		}
	}
	for _, follower := range leader.others(voters) {
		if err := follower.ConfirmLeadership(ctx); !isNotWritten(err) || !errors.Is(err, ErrNotLeader) {
			t.Fatalf("a follower: %v, want a refusal of a node that does not lead", err)
		}
	}
}

func TestTheOnlyVoterNeedsNobody(t *testing.T) {
	voters := startVoters(t, 1, false)
	only := leaderOf(t, voters)
	if !only.SoleVoter() {
		t.Fatal("the only voter does not know that it is")
	}
	asked := only.contacts.now()
	if err := only.ConfirmLeadership(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if now := only.contacts.now(); now != asked {
		t.Fatalf("the only voter sent %d requests to confirm itself", now-asked)
	}
}

// standStill restarts a voter with a lease that does not end, as on a machine
// whose clock stands still, makes it the leader and pauses it.
func standStill(t *testing.T, voters []*raftVoter) (former *raftVoter, resume func()) {
	t.Helper()
	former = voters[0]
	former.stop(t)
	former.cfg.HeartbeatMS, former.cfg.ElectionMS, former.cfg.LeaderLeaseMS = 60_000, 60_000, 60_000
	former.start(t)
	return former, former.leadAndPause(t, voters)
}

// The process of a leader stands still while the others elect another and go on.
// When it runs again it still takes itself for the leader, and a majority tells
// it otherwise.
func TestAFormerLeaderIsNotConfirmed(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 5)
	former, resume := standStill(t, voters)
	rest := former.others(voters)
	write(t, rest, 6, 10)
	resume()
	if !former.IsLeader() {
		t.Fatal("the former leader has noticed something, so this test shows nothing")
	}
	if err := former.ConfirmLeadership(testContext(t)); !isNotWritten(err) {
		t.Fatalf("the former leader was confirmed: %v", err)
	}
	wait.Until(t, wait.DefaultTimeout, "the former leader to follow", func() bool { return !former.IsLeader() })
	former.awaitState(t, written(10))
}

// A leader that reaches nobody is told so within the bound of the caller. It
// does not wait for its lease, which a clock that stands still never ends.
func TestALeaderThatReachesNobodyIsNotConfirmed(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 5)
	former, _ := standStill(t, voters)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := former.ConfirmLeadership(ctx)
	if !isNotWritten(err) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a leader that nobody answers: %v, want the end of the wait as a refusal", err)
	}
	if took := time.Since(started); took > wait.DefaultTimeout {
		t.Fatalf("the refusal took %s", took)
	}
	if !former.IsLeader() {
		t.Fatal("the leader gave up by itself, so this test shows nothing about the bound")
	}
}

// lastingLeader makes the first of the voters, which have five writes, a
// leader that nothing in the test can replace without its help, whatever the
// machine is busy with. It gets a lease that does not end, so it does not
// give up when few answer. Its heartbeats are then far apart and the others
// would elect one of themselves, so of them only as many keep running as
// cannot do that: fewer than a majority. It returns the leader and those.
func lastingLeader(t *testing.T, voters []*raftVoter) (leader *raftVoter, running []*raftVoter) {
	t.Helper()
	for _, v := range voters {
		v.awaitState(t, written(5))
	}
	leader, running = voters[0], voters[1:(len(voters)+1)/2]
	for _, v := range voters[(len(voters)+1)/2:] {
		v.stop(t)
	}
	leader.stop(t)
	leader.cfg.HeartbeatMS, leader.cfg.ElectionMS, leader.cfg.LeaderLeaseMS = 60_000, 60_000, 60_000
	leader.start(t)
	ctx := testContext(t)
	wait.Until(t, wait.DefaultTimeout, leader.cfg.SelfID+" to lead", func() bool {
		_ = leaderOf(t, append([]*raftVoter{leader}, running...)).TransferLeadership(ctx, leader.cfg.SelfID)
		return leader.leads()
	})
	return leader, running
}

// The node hands the leadership over while a round is asking, as an operator
// or a rebalancing does in the middle of traffic. The round ends with the
// leadership. It does not go on until its bound, so the answers that wait for
// it go to the new leader at once.
//
// Of five voters two are down, and the answers of a third stay on their way:
// with the heir alone the leader has no majority, and the round goes on
// asking. The heir has one with the leader and the third.
func TestARoundEndsWithTheLeadership(t *testing.T) {
	voters := startVoters(t, 5, false)
	write(t, voters, 1, 5)
	leader, running := lastingLeader(t, voters)
	heir, silent := running[0], running[1]
	ctx := testContext(t)
	if err := leader.ConfirmLeadership(ctx); err != nil {
		t.Fatalf("the leader with two of its four followers: %v", err)
	}

	leader.network.hold(t, leader.cfg.BindAddr, silent.cfg.BindAddr)
	before := leader.network.requests(silent.cfg.BindAddr)
	asked := make(chan error, 1)
	began := time.Now()
	// goroutine: ends with the round, which the leadership or confirmWait ends.
	go func() { asked <- leader.ConfirmLeadership(ctx) }()
	wait.Until(t, wait.DefaultTimeout, "the round to have asked", func() bool {
		return leader.network.requests(silent.cfg.BindAddr) > before && leader.network.answersOnTheirWay() > 0
	})
	select {
	case err := <-asked:
		t.Fatalf("the round ended with one follower of four: %v", err)
	default:
	}

	if err := leader.TransferLeadership(ctx, heir.cfg.SelfID); err != nil {
		t.Fatalf("the handover: %v", err)
	}
	select {
	case err := <-asked:
		if !isNotWritten(err) || !errors.Is(err, ErrNotLeader) {
			t.Fatalf("the round ended with %v after %s, want the refusal of a node that does not lead", err, time.Since(began))
		}
	case <-time.After(confirmWait / 2):
		t.Fatalf("the round still asks %s after the leadership has ended", confirmWait/2)
	}
	if !heir.leads() {
		t.Fatal("the heir does not lead")
	}
}

// A member without a vote answers the leader like every other, and
// hashicorp/raft counts its answer in a verification. It has no say in who
// leads: the voters may have elected another leader, whom it follows a
// moment later. Its answer confirms nothing, and a leader that only it
// answers does not ask it as fast as it answers.
func TestAMemberWithoutAVoteConfirmsNothing(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 5)
	leader, running := lastingLeader(t, voters)
	ctx := testContext(t)
	added := newcomer(t, voters, "n4")
	if _, err := leader.AddNonvoter(ctx, "n4", added.cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	added.awaitVotes(t, map[string]bool{"n1": true, "n2": true, "n3": true, "n4": false})
	added.awaitState(t, written(5))
	if leader.SoleVoter() {
		t.Fatal("one of three voters takes itself for the only one")
	}
	if err := leader.ConfirmLeadership(ctx); err != nil {
		t.Fatalf("the leader with one of the two other voters and a member without a vote: %v", err)
	}

	// The last of the other voters goes. Only the member without a vote
	// answers from now on.
	running[0].stop(t)
	const patience = 300 * time.Millisecond
	asked := leader.network.requests(added.cfg.BindAddr)
	bounded, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	err := leader.ConfirmLeadership(bounded)
	if !isNotWritten(err) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a leader that only a member without a vote answers: %v, want the end of the wait as a refusal", err)
	}
	if !leader.IsLeader() {
		t.Fatal("the leader gave up by itself, so this test shows nothing about the count")
	}
	// One verification for each pause, and some for the heartbeats it makes.
	if got, most := leader.network.requests(added.cfg.BindAddr)-asked, 4*int(patience/confirmPause); got > most {
		t.Fatalf("the leader asked the member without a vote %d times in %s, want %d at most", got, patience, most)
	}
}

// answeredBefore brings a group to the state that misleads hashicorp/raft: the
// answer of one follower to a heartbeat is on its way to the leader, the leader
// stands still, and the others have elected another and gone on. It returns the
// former leader, the follower whose answer is on its way, the other one, and
// what lets the answer arrive and the leader go on.
func answeredBefore(t *testing.T) (former, answering, other *raftVoter, arrive, resume func()) {
	t.Helper()
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 5)
	former = voters[0]
	former.stop(t)
	// The first heartbeat that nobody asks for comes a minute after it leads.
	former.cfg.HeartbeatMS, former.cfg.ElectionMS, former.cfg.LeaderLeaseMS = 600_000, 600_000, 600_000
	former.start(t)
	ctx := testContext(t)
	wait.Until(t, wait.DefaultTimeout, former.cfg.SelfID+" to lead", func() bool {
		_ = leaderOf(t, voters).TransferLeadership(ctx, former.cfg.SelfID)
		return former.leads()
	})
	rest := former.others(voters)
	answering, other = rest[0], rest[1]
	rest[0].awaitState(t, written(5))
	rest[1].awaitState(t, written(5))

	// A verification makes the leader send a heartbeat to both. The other
	// follower confirms it, and the answer of this one stays on its way.
	arrive = former.network.hold(t, former.cfg.BindAddr, answering.cfg.BindAddr)
	toThis, toOther := former.heartbeatsTo(answering), former.heartbeatsTo(other)
	if err := await(ctx, former.raft.VerifyLeader()); err != nil {
		t.Fatalf("the leader of a healthy group: %v", err)
	}
	// Any answer of the other follower ends the verification, and the heartbeats can be
	// still to come then. The leader sends a follower one heartbeat at a time. If one of
	// these waited in the pause, the next verification would send that follower none.
	wait.Until(t, wait.DefaultTimeout, "both followers to answer the heartbeat", func() bool {
		return former.heartbeatsTo(answering).answered > toThis.answered && former.heartbeatsTo(other).answered > toOther.answered
	})
	resume = former.network.pause(t, former.cfg.BindAddr)
	write(t, rest, 6, 10)
	if !former.IsLeader() {
		t.Fatal("the former leader has noticed something, so this test shows nothing")
	}
	return former, answering, other, arrive, resume
}

// hashicorp/raft takes the answer to a heartbeat that left before a
// verification for a vote in it. This test holds the library to that: once it
// fails, VerifyLeader alone confirms a leadership, and ConfirmLeadership has
// nothing left to add.
func TestTheLibraryCountsAnAnswerFromBeforeTheVerification(t *testing.T) {
	former, _, other, arrive, _ := answeredBefore(t)
	asked := former.heartbeatsTo(other).sent
	verified := make(chan error, 1)
	go func() { verified <- former.raft.VerifyLeader().Error() }()
	// The verification is registered once its heartbeat to the other follower
	// leaves, which it cannot: the leader stands still.
	wait.Until(t, wait.DefaultTimeout, "the verification to ask", func() bool {
		return former.heartbeatsTo(other).sent > asked
	})
	arrive()
	select {
	case err := <-verified:
		if err != nil {
			t.Fatalf("the library did not count the answer: %v", err)
		}
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("the library waits for an answer to its own heartbeat: it no longer counts an earlier one")
	}
}

// The same answer arrives while this package confirms the leadership. The
// library counts it, and the confirmation asks again, because the follower
// accepted a request that left before the confirmation began.
func TestAnAnswerFromBeforeTheCallDoesNotConfirm(t *testing.T) {
	former, answering, other, arrive, resume := answeredBefore(t)
	asked := former.heartbeatsTo(other).sent
	confirmed := make(chan error, 1)
	go func() { confirmed <- former.ConfirmLeadership(context.Background()) }()
	wait.Until(t, wait.DefaultTimeout, "the confirmation to ask", func() bool {
		return former.heartbeatsTo(other).sent > asked
	})
	again := former.heartbeatsTo(answering).sent
	arrive()
	// The leader has counted the answer once it sends the follower the next
	// heartbeat.
	wait.Until(t, wait.DefaultTimeout, "the follower to be asked again", func() bool {
		return former.heartbeatsTo(answering).sent > again
	})
	select {
	case err := <-confirmed:
		t.Fatalf("the confirmation ended on an answer from before it began: %v", err)
	default:
	}
	resume()
	if err := <-confirmed; !isNotWritten(err) {
		t.Fatalf("the former leader was confirmed: %v", err)
	}
}
