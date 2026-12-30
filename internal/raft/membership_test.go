package raft

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// newcomer starts a node that has never been part of a group and knows no
// peers: whoever leads the voters has to add it.
func newcomer(t *testing.T, voters []*raftVoter, id string) *raftVoter {
	t.Helper()
	cfg := voters[0].cfg
	cfg.Path, cfg.SelfID, cfg.BindAddr, cfg.Bootstrap, cfg.PeerAddrs = t.TempDir(), id, "voter-"+id, false, nil
	v := &raftVoter{network: voters[0].network, cfg: cfg}
	t.Cleanup(func() { v.stop(t) })
	v.start(t)
	return v
}

// A leader makes itself known before it sends the list of the members. Until
// that one is there the node cannot tell what it is in the group, and names
// nobody that it could send a request to.
func TestANodeWithoutMembersKnowsNoLeader(t *testing.T) {
	network := &memoryNetwork{}
	patient := Config{HeartbeatMS: 60_000, ElectionMS: 60_000, LeaderLeaseMS: 30_000} // it does not forget the leader during the test
	added := newcomer(t, []*raftVoter{{network: network, cfg: patient}}, "n4")
	leader := hraft.NewNetworkTransport(greeting(network.join("voter-n1"), Config{}), 1, time.Second, io.Discard)
	t.Cleanup(func() { _ = leader.Close() })

	var heard hraft.AppendEntriesResponse
	err := leader.AppendEntries("n4", hraft.ServerAddress(added.cfg.BindAddr), &hraft.AppendEntriesRequest{
		RPCHeader: hraft.RPCHeader{ProtocolVersion: hraft.ProtocolVersionMax, ID: []byte("n1"), Addr: []byte("voter-n1")}, Term: 1,
	}, &heard)
	if err != nil || !heard.Success {
		t.Fatalf("the heartbeat: %+v, %v", heard, err)
	}
	if _, id := added.raft.LeaderWithID(); id != "n1" {
		t.Fatalf("Raft names %q as the leader; the test is about one it has heard from", id)
	}
	if id, addr := added.LeaderInfo(); id != "" || addr != "" || added.Standing() != membership.NotAdded {
		t.Fatalf("a node that is %s follows %s at %s", added.Standing(), id, addr)
	}
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	t.Cleanup(cancel)
	return ctx
}

// votes maps the members of the configuration that a node has to whether they
// vote.
func votes(t *testing.T, d *DB) map[string]bool {
	t.Helper()
	members, err := d.Configuration()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, m := range members {
		out[m.ID] = m.Voter
	}
	return out
}

// awaitVotes waits until a node has a configuration with these members.
func (v *raftVoter) awaitVotes(t *testing.T, want map[string]bool) {
	t.Helper()
	same := func() bool {
		got := votes(t, v.DB)
		if len(got) != len(want) {
			return false
		}
		for id, votes := range want {
			if has, ok := got[id]; !ok || has != votes {
				return false
			}
		}
		return true
	}
	if !wait.Poll(wait.DefaultTimeout, same) {
		t.Fatalf("%s has the members %v, want %v", v.cfg.SelfID, votes(t, v.DB), want)
	}
}

// A node with an empty directory becomes a member without a vote, gets the
// state as a snapshot because the log no longer reaches back, and votes once
// it is promoted. The group goes on without one of the first three then.
func TestANewMemberCatchesUpAndVotes(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 150)
	leader := leaderOf(t, voters)
	for _, v := range voters {
		v.awaitState(t, written(150))
		// With one entry left in the log, only a snapshot brings the rest.
		cfg := v.raft.ReloadableConfig()
		cfg.TrailingLogs = 1
		if err := errors.Join(v.raft.ReloadConfig(cfg), v.Snapshot()); err != nil {
			t.Fatal(err)
		}
	}
	ctx := testContext(t)
	added := newcomer(t, voters, "n4")
	if got := votes(t, added.DB); len(got) != 0 {
		t.Fatalf("a new node starts with the members %v", got)
	}

	index, err := leader.AddNonvoter(ctx, "n4", added.cfg.BindAddr, 0)
	if err != nil {
		t.Fatal(err)
	}
	added.awaitVotes(t, map[string]bool{"n1": true, "n2": true, "n3": true, "n4": false})
	added.awaitState(t, written(150))
	if s := added.raft.Stats()["last_snapshot_index"]; s == "0" {
		t.Fatal("the new member got the log entry by entry; the test is about a snapshot")
	}
	if p := added.Progress(); p.AppliedIndex < index-1 || p.LastIndex < p.AppliedIndex || p.Term != leader.Progress().Term {
		t.Fatalf("the new member reports %+v after entry %d", p, index)
	}

	if _, err := leader.AddVoter(ctx, "n4", added.cfg.BindAddr, index); err != nil {
		t.Fatal(err)
	}
	all := append(slices.Clone(voters), added)
	for _, v := range all {
		v.awaitVotes(t, map[string]bool{"n1": true, "n2": true, "n3": true, "n4": true})
	}
	// Three of four are the quorum now, and the new member is one of them.
	for _, v := range voters {
		if v != leader {
			v.stop(t)
			break
		}
	}
	write(t, all, 151, 160)
	added.awaitState(t, written(160))
}

// A change that was decided on an older configuration does nothing: the one
// who decided it has to look again. That is what keeps a node that has lost
// its leadership from undoing what the next leader did.
func TestAChangeDecidedOnAnOlderConfigurationIsRefused(t *testing.T) {
	voters := startVoters(t, 3, false)
	leader, ctx := leaderOf(t, voters), testContext(t)
	added := newcomer(t, voters, "n4")
	learned, err := leader.AddNonvoter(ctx, "n4", added.cfg.BindAddr, 0)
	if err != nil {
		t.Fatal(err)
	}

	before := votes(t, leader.DB)
	fence, err := leader.FenceConfiguration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fence <= learned {
		t.Fatalf("the fence is entry %d, the change before it was %d", fence, learned)
	}
	if after := votes(t, leader.DB); len(after) != 4 || after["n4"] != before["n4"] || !after["n1"] || !after["n2"] || !after["n3"] {
		t.Fatalf("the fence made %v out of %v", after, before)
	}

	var refused *ChangeRefusedError
	for name, change := range map[string]func() (uint64, error){
		"promote": func() (uint64, error) { return leader.AddVoter(ctx, "n4", added.cfg.BindAddr, learned) },
		"add":     func() (uint64, error) { return leader.AddNonvoter(ctx, "n5", "voter-n5", learned) },
		"remove":  func() (uint64, error) { return leader.RemoveServer(ctx, "n4", learned) },
		"demote":  func() (uint64, error) { return leader.DemoteVoter(ctx, "n4", learned) },
	} {
		if _, err := change(); !errors.As(err, &refused) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("%s after the fence: %v, want it refused", name, err)
		}
	}
	if after := votes(t, leader.DB); len(after) != 4 || after["n4"] {
		t.Fatalf("a refused change left %v", after)
	}
	if _, err := leader.AddVoter(ctx, "n4", added.cfg.BindAddr, fence); err != nil {
		t.Fatalf("the change decided after the fence: %v", err)
	}
}

// Raft checks what a change would leave: two members never share an address.
func TestAnAddressBelongsToOneMember(t *testing.T) {
	voters := startVoters(t, 2, false)
	leader := leaderOf(t, voters)
	var refused *ChangeRefusedError
	if _, err := leader.AddNonvoter(testContext(t), "n9", "voter-1", 0); !errors.As(err, &refused) {
		t.Fatalf("a second member at the address of n1: %v, want it refused", err)
	}
}

func TestOnlyTheLeaderChangesTheMembers(t *testing.T) {
	voters := startVoters(t, 3, false)
	leader, ctx := leaderOf(t, voters), testContext(t)
	follower := voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != leader })]
	follower.awaitVotes(t, map[string]bool{"n1": true, "n2": true, "n3": true})
	for name, call := range map[string]func() error{
		"fence":    func() error { _, err := follower.FenceConfiguration(ctx); return err },
		"add":      func() error { _, err := follower.AddNonvoter(ctx, "n4", "voter-4", 0); return err },
		"promote":  func() error { _, err := follower.AddVoter(ctx, "n4", "voter-4", 0); return err },
		"demote":   func() error { _, err := follower.DemoteVoter(ctx, leader.SelfID(), 0); return err },
		"remove":   func() error { _, err := follower.RemoveServer(ctx, leader.SelfID(), 0); return err },
		"transfer": func() error { return follower.TransferLeadership(ctx, follower.SelfID()) },
		"survey":   func() error { _, err := follower.Survey(ctx, 0, nil); return err },
	} {
		if err := call(); !errors.Is(err, ErrNotLeader) || !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Errorf("%s on a follower: %v, want ErrNotLeader with leader_unavailable", name, err)
		}
	}
	// The leader itself would step down with its own removal.
	var refused *ChangeRefusedError
	_, removed := leader.RemoveServer(ctx, leader.SelfID(), 0)
	_, demoted := leader.DemoteVoter(ctx, leader.SelfID(), 0)
	if !errors.As(removed, &refused) || !errors.As(demoted, &refused) {
		t.Errorf("the leader takes itself out: %v and %v, want both refused", removed, demoted)
	}
}

// A member that was removed is a follower nobody writes to. It never leads,
// and it can be added again as it is.
func TestARemovedMemberCanBeAddedAgain(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 20)
	leader, ctx := leaderOf(t, voters), testContext(t)
	gone := voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != leader })]
	rest := slices.DeleteFunc(slices.Clone(voters), func(v *raftVoter) bool { return v == gone })

	index, err := leader.RemoveServer(ctx, gone.SelfID(), 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{rest[0].SelfID(): true, rest[1].SelfID(): true}
	for _, v := range voters {
		v.awaitVotes(t, want)
	}
	// It has heard from the leader an instant ago, and must not send anybody
	// there any more.
	if id, addr := gone.LeaderInfo(); id != "" || addr != "" {
		t.Fatalf("the removed member follows %s at %s", id, addr)
	}
	write(t, rest, 21, 40)
	if again, err := leader.RemoveServer(ctx, gone.SelfID(), index); err != nil || again <= index {
		t.Fatalf("removed again: entry %d after %d, %v", again, index, err)
	}
	if gone.IsLeader() {
		t.Fatal("the removed member leads")
	}

	if _, err := leader.AddNonvoter(ctx, gone.SelfID(), gone.cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	gone.awaitState(t, written(40))
	if _, err := leader.AddVoter(ctx, gone.SelfID(), gone.cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := leader.DemoteVoter(ctx, gone.SelfID(), 0); err != nil {
		t.Fatal(err)
	}
	want[gone.SelfID()] = false
	gone.awaitVotes(t, want)
}

// Without a quorum a change does not come to an end. The caller learns that it
// may still take effect.
func TestAChangeWithoutAQuorumHasNoKnownOutcome(t *testing.T) {
	voters := startVoters(t, 3, false)
	leader := leaderOf(t, voters)
	for _, v := range voters {
		if v != leader {
			v.stop(t)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := leader.AddNonvoter(ctx, "n4", "voter-4", 0)
	if !errors.Is(err, domain.ErrOutcomeUnknown) && !errors.Is(err, domain.ErrLeaderUnavailable) {
		t.Fatalf("a change without a quorum: %v, want a code that says what became of it", err)
	}
	wait.Until(t, wait.DefaultTimeout, "the leader to step down", func() bool { return !leader.IsLeader() })
	if _, err := leader.AddNonvoter(testContext(t), "n4", "voter-4", 0); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("a change on a node that has stepped down: %v", err)
	}
}

func TestSurveyTellsWhoIsThere(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 10)
	leader, ctx := leaderOf(t, voters), testContext(t)

	entry, err := leader.FenceConfiguration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	survey, err := leader.Survey(ctx, entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(survey.Members) != 3 || survey.LastIndex < entry {
		t.Fatalf("a survey of three voters: %+v", survey)
	}
	for i, m := range survey.Members {
		if m.ID != voters[i].SelfID() || m.Addr != voters[i].cfg.BindAddr || !m.Voter || !m.Answers || m.LastContact.IsZero() || m.LastLog < entry {
			t.Errorf("member %d: %+v, want it to answer and to have entry %d", i, m, entry)
		}
	}

	gone := voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != leader })]
	gone.stop(t)
	if entry, err = leader.FenceConfiguration(ctx); err != nil {
		t.Fatal(err)
	}
	if survey, err = leader.Survey(ctx, entry, nil); err != nil {
		t.Fatal(err)
	}
	for _, m := range survey.Members {
		if there := m.ID != gone.cfg.SelfID; m.Answers != there || (m.LastLog >= entry) != there || m.LastContact.IsZero() {
			t.Errorf("after %s has gone: %+v, the entry is %d", gone.cfg.SelfID, m, entry)
		}
	}
	// Whoever only shows the members does not wait for the one that is gone.
	asked := time.Now()
	if _, err := leader.Survey(ctx, 0, nil); err != nil || time.Since(asked) > leader.cfg.answerWindow()/2 {
		t.Errorf("a survey to look at took %s: %v", time.Since(asked), err)
	}
	left, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := leader.Survey(left, entry+1000, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("a survey whose caller has left: %v", err)
	}
}

// A member can answer every heartbeat and get nothing of the log. A survey
// must not take it for one that could confirm a write.
func TestSurveyTellsWhoGetsTheLog(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 10)
	leader, ctx := leaderOf(t, voters), testContext(t)
	starved := voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != leader })]
	starved.awaitState(t, written(10))
	leader.network.starve(starved.cfg.BindAddr)

	entry, err := leader.FenceConfiguration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	survey, err := leader.Survey(ctx, entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range survey.Members {
		if gets := m.ID != starved.SelfID(); !m.Answers || (m.LastLog >= entry) != gets {
			t.Errorf("%s gets no log: %+v, the entry is %d", starved.SelfID(), m, entry)
		}
	}
}

func TestTransferLeadership(t *testing.T) {
	voters := startVoters(t, 3, false)
	ctx := testContext(t)
	leader := leaderOf(t, voters)
	if _, err := leader.AddNonvoter(ctx, "n4", newcomer(t, voters, "n4").cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	var noVoter *NotVoterError
	for _, id := range []string{"n4", "n5"} {
		if err := leader.TransferLeadership(ctx, id); !errors.As(err, &noVoter) || noVoter.ID != id {
			t.Fatalf("transfer to %s, which does not vote: %v", id, err)
		}
	}
	for i := range voters {
		to := voters[i]
		leader = leaderOf(t, voters)
		if err := leader.TransferLeadership(ctx, to.SelfID()); err != nil {
			t.Fatalf("transfer from %s to %s: %v", leader.SelfID(), to.SelfID(), err)
		}
		if id, _ := leader.LeaderInfo(); id != to.SelfID() || !to.IsLeader() {
			t.Fatalf("%s sees %s lead after the transfer to %s", leader.SelfID(), id, to.SelfID())
		}
		write(t, []*raftVoter{to}, 10*i+1, 10*i+10)
	}
	for _, v := range voters {
		v.awaitState(t, written(30))
	}
}

// writeUntil has a few writers write to a voter until each of them is refused or stop is
// closed, and returns the refusals and how many writes were acknowledged.
func writeUntil(v *raftVoter, stop <-chan struct{}) (refusals func() ([]error, int)) {
	const writers = 4
	refused, acknowledged := make([]error, writers), make([]int, writers)
	var writes sync.WaitGroup
	for w := range writers {
		writes.Go(func() {
			for i := 0; refused[w] == nil; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if refused[w] = v.Set(fmt.Appendf(nil, "codeq/%d/%d", w, i), nil); refused[w] == nil {
					acknowledged[w]++
				}
			}
		})
	}
	return func() (errs []error, acks int) {
		writes.Wait()
		for w, err := range refused {
			if acks += acknowledged[w]; err != nil {
				errs = append(errs, err)
			}
		}
		return errs, acks
	}
}

// A write that comes while the leadership moves is refused when the next leader is
// there, and not before: whoever sent it would find no leader until then.
func TestAWriteWaitsForTheEndOfATransfer(t *testing.T) {
	voters := startVoters(t, 3, false)
	for range voters {
		leader := leaderOf(t, voters)
		to := voters[(slices.Index(voters, leader)+1)%len(voters)]
		refusals := writeUntil(leader, nil)
		if err := leader.TransferLeadership(testContext(t), to.SelfID()); err != nil {
			t.Fatal(err)
		}
		errs, _ := refusals()
		for _, err := range errs {
			if !errors.Is(err, ErrNotLeader) || !errors.Is(err, domain.ErrLeaderUnavailable) {
				t.Errorf("a write during the transfer: %v, want ErrNotLeader", err)
			}
		}
	}
}

// A transfer that fails holds the writes up and refuses none.
func TestAWriteOutlastsATransferThatFails(t *testing.T) {
	voters := startVoters(t, 3, false)
	leader := leaderOf(t, voters)
	gone := voters[(slices.Index(voters, leader)+1)%len(voters)]
	gone.stop(t)
	failed := make(chan struct{})
	refusals := writeUntil(leader, failed)
	var notArrived *TransferError
	if err := leader.TransferLeadership(testContext(t), gone.cfg.SelfID); !errors.As(err, &notArrived) {
		t.Fatalf("transfer to a voter that is down: %v", err)
	}
	close(failed)
	if errs, acks := refusals(); len(errs) > 0 || acks == 0 {
		t.Errorf("%d writes were acknowledged, and these were refused: %v", acks, errs)
	}
}

// Raft gives up on a voter it does not reach and goes on leading.
func TestTransferToAVoterThatIsDown(t *testing.T) {
	voters := startVoters(t, 3, false)
	leader, ctx := leaderOf(t, voters), testContext(t)
	gone := voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != leader })]
	rest := slices.DeleteFunc(slices.Clone(voters), func(v *raftVoter) bool { return v == gone })
	gone.stop(t)
	var failed *TransferError
	if err := leader.TransferLeadership(ctx, gone.cfg.SelfID); !errors.As(err, &failed) || failed.To != gone.cfg.SelfID || failed.Unwrap() == nil {
		t.Fatalf("transfer to a voter that is down: %v", err)
	}
	write(t, rest, 1, 5)
}
