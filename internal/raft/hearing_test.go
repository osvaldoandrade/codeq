package raft

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// loseDisk empties the data directory of a voter that is stopped. When it starts
// again it waits to be added.
func (v *raftVoter) loseDisk(t *testing.T) {
	t.Helper()
	if err := errors.Join(os.RemoveAll(v.cfg.Path), os.MkdirAll(v.statePath(), 0o700)); err != nil {
		t.Fatal(err)
	}
	v.cfg.Bootstrap, v.cfg.Waiting, v.cfg.Since = false, true, 0
}

// awaitAsked waits until somebody has sent a voter a few more requests. It returns
// early when over says that there is nothing to wait for.
func (v *raftVoter) awaitAsked(t *testing.T, over func() bool) {
	t.Helper()
	target := v.network.requests(v.cfg.BindAddr) + 6
	wait.Until(t, wait.DefaultTimeout, "somebody to ask "+v.cfg.SelfID, func() bool {
		return v.network.requests(v.cfg.BindAddr) >= target || over()
	})
}

// others returns the voters that are not v, in order.
func (v *raftVoter) others(voters []*raftVoter) []*raftVoter {
	return slices.DeleteFunc(slices.Clone(voters), func(other *raftVoter) bool { return other == v })
}

// anyLeads reports whether one of the running voters leads.
func anyLeads(voters ...*raftVoter) bool { return slices.ContainsFunc(voters, (*raftVoter).leads) }

// A write counts as soon as two of three voters have it. Then one of the two
// loses its disk, while the third voter, which lacks the write, comes back. The
// empty voter does not make that one the leader.
func TestAnEmptyVoterElectsNobody(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 10)
	leader := leaderOf(t, voters)
	rest := leader.others(voters)
	away, lost := rest[0], rest[1]
	away.awaitState(t, written(10))
	away.stop(t)
	write(t, voters, 11, 20)
	if lost.leads() { // the leadership has moved meanwhile
		leader, lost = lost, leader
	}
	leader.stop(t)
	lost.stop(t)

	lost.loseDisk(t)
	lost.start(t)
	away.start(t)
	lost.awaitAsked(t, func() bool { return anyLeads(away, lost) })
	if anyLeads(away, lost) {
		t.Fatal("a voter without the last writes leads")
	}
	leader.start(t)
	away.awaitState(t, written(20))
	if at := lost.Progress(); at.LastIndex != 0 {
		t.Errorf("a voter that waits has the log up to entry %d", at.LastIndex)
	}
}

// Nodes without anything wait until one of them forms the group, and until they are
// told that they belong to it. Before that they hold nothing, also after a restart.
func TestAGroupIsFormedWhileItsNodesRun(t *testing.T) {
	voters := startVoters(t, 3, false)
	for _, v := range voters {
		v.stop(t)
		v.loseDisk(t)
	}
	for range 2 {
		for _, v := range voters {
			v.stop(t)
			v.start(t)
			if held, err := HasState(v.pebble); held || err != nil {
				t.Fatalf("%s holds something before there is a group: %v %v", v.cfg.SelfID, held, err)
			}
		}
	}
	first := voters[0]
	if err := first.Form(); err != nil {
		t.Fatal(err)
	}
	if held, err := HasState(first.pebble); !held || err != nil {
		t.Fatalf("the node that has formed the group holds something: %v %v", held, err)
	}
	if err := first.Form(); !errors.Is(err, hraft.ErrCantBootstrap) {
		t.Errorf("a second group on the same node: %v", err)
	}
	if err := first.Arrive(); err != nil {
		t.Fatal(err)
	}
	for _, v := range voters[1:] {
		v.awaitAsked(t, func() bool { return anyLeads(voters...) })
		if anyLeads(voters...) {
			t.Fatal("a group has a leader while two of its three nodes do not take part")
		}
	}
	for _, v := range voters[1:] {
		if err := v.Arrive(); err != nil {
			t.Fatal(err)
		}
	}
	write(t, voters, 1, 10)
	for _, v := range voters {
		v.awaitState(t, written(10))
		v.awaitVotes(t, map[string]bool{"n1": true, "n2": true, "n3": true})
	}
}

// The process of a leader stands still while the others go on without it. When it
// runs again it takes itself for the leader for as long as a quorum answers. The
// voter that has forgotten the later term is no part of that quorum.
func TestAnEmptyVoterKeepsNoFormerLeader(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 10)
	former := voters[0]
	former.stop(t)
	former.cfg.HeartbeatMS, former.cfg.ElectionMS, former.cfg.LeaderLeaseMS = 60_000, 60_000, 60_000
	former.start(t)
	resume := former.leadAndPause(t, voters)
	rest := former.others(voters)
	write(t, rest, 11, 20)
	away := leaderOf(t, rest)
	lost := away.others(rest)[0]
	lost.awaitState(t, written(20))
	away.stop(t)
	lost.stop(t)

	lost.loseDisk(t)
	lost.start(t)
	resume()
	if !former.IsLeader() {
		t.Fatal("the former leader has noticed something, so this test shows nothing")
	}
	answer := make(chan error, 1)
	b := former.Batch()
	defer b.Close()
	if err := numbered(b, 99); err != nil {
		t.Fatal(err)
	}
	go func() { answer <- former.Replicate(b.Repr()) }()
	lost.awaitAsked(t, func() bool { return len(answer) > 0 })
	if len(answer) > 0 {
		t.Fatalf("the former leader has got an answer from an empty voter, and its write ends with: %v", <-answer)
	}

	// The leader of today comes back, and what it has confirmed is what counts.
	away.start(t)
	away.awaitState(t, written(20))
	write(t, []*raftVoter{away}, 21, 25)
	former.awaitState(t, written(25))
	if err := <-answer; err == nil {
		t.Error("the write of the former leader counts, and nobody has it")
	}
}

// leadAndPause makes v the leader and pauses it before anybody can take the lead
// away again.
func (v *raftVoter) leadAndPause(t *testing.T, voters []*raftVoter) (resume func()) {
	t.Helper()
	wait.Until(t, wait.DefaultTimeout, v.cfg.SelfID+" to lead and stand still", func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_ = leaderOf(t, voters).TransferLeadership(ctx, v.cfg.SelfID)
		resume = v.network.pause(t, v.cfg.BindAddr)
		if !v.IsLeader() {
			resume()
			return false
		}
		return true
	})
	return resume
}

// While n1 was away, n4 came and n3 was removed. It lost its disk and is being
// added again. For n1 the voters are still n1, n2 and n3, so the vote of n3 is all
// that it needs, and it lacks everything that happened since.
func TestAJoiningNodeElectsNobodyFromItsPast(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 10)
	past := leaderOf(t, voters)
	past.stop(t)
	rest := past.others(voters)
	leader := leaderOf(t, rest)
	lost := leader.others(rest)[0]
	added := newcomer(t, voters, "n4")
	ctx := testContext(t)
	if _, err := leader.AddVoter(ctx, added.cfg.SelfID, added.cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := leader.RemoveServer(ctx, lost.cfg.SelfID, 0); err != nil {
		t.Fatal(err)
	}
	write(t, []*raftVoter{leader}, 11, 20)
	lost.stop(t)
	lost.loseDisk(t)
	lost.start(t)
	lost.Admit(leader.Progress().Term)
	added.awaitState(t, written(20))
	leader.stop(t)
	added.stop(t)

	past.start(t)
	lost.awaitAsked(t, past.leads)
	if past.leads() {
		t.Fatal("a node that is being added has elected a leader from before that")
	}
	leader.start(t)
	added.start(t)
	past.awaitState(t, written(20))
}

// peer sends single requests to a node, as another one would.
type peer struct {
	*hraft.NetworkTransport
	header hraft.RPCHeader
	target hraft.ServerAddress
}

func newPeer(t *testing.T, v *raftVoter) peer {
	t.Helper()
	p := peer{
		NetworkTransport: hraft.NewNetworkTransport(greeting(v.network.join("voter-n9"), Config{}), 1, wait.DefaultTimeout, io.Discard),
		header:           hraft.RPCHeader{ProtocolVersion: hraft.ProtocolVersionMax, ID: []byte("n9"), Addr: []byte("voter-n9")},
		target:           hraft.ServerAddress(v.cfg.BindAddr),
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// entries sends entries in a term, or a heartbeat when there are none. The node
// has everything before the first one, and all of them are committed.
func (p peer) entries(term uint64, entries ...*hraft.Log) error {
	var commit uint64
	if n := len(entries); n > 0 {
		commit = entries[n-1].Index
	}
	return p.lead(term, commit, entries...)
}

// lead sends entries of a log that is committed up to the entry commit. Without
// one the request is a heartbeat.
func (p peer) lead(term, commit uint64, entries ...*hraft.Log) error {
	request := &hraft.AppendEntriesRequest{RPCHeader: p.header, Term: term, Entries: entries, LeaderCommitIndex: commit}
	var answer hraft.AppendEntriesResponse
	err := p.AppendEntries("n1", p.target, request, &answer)
	if err == nil && !answer.Success {
		err = errors.New("refused by Raft")
	}
	return err
}

// snapshot sends a snapshot of the size of many requests.
func (p peer) snapshot(term uint64) error {
	state := strings.Repeat("\x03\x80", 1<<16) // each pair reads as the request to start an election
	request := &hraft.InstallSnapshotRequest{RPCHeader: p.header, Term: term, SnapshotVersion: 99, Size: int64(len(state))}
	return p.InstallSnapshot("n1", p.target, request, &hraft.InstallSnapshotResponse{}, strings.NewReader(state))
}

// elect asks for a vote, for the promise of one and for an election.
func (p peer) elect(term uint64) []error {
	return []error{
		p.RequestVote("n1", p.target, &hraft.RequestVoteRequest{RPCHeader: p.header, Term: term, LastLogIndex: 100, LastLogTerm: term}, &hraft.RequestVoteResponse{}),
		p.RequestPreVote("n1", p.target, &hraft.RequestPreVoteRequest{RPCHeader: p.header, Term: term, LastLogIndex: 100, LastLogTerm: term}, &hraft.RequestPreVoteResponse{}),
		p.TimeoutNow("n1", p.target, &hraft.TimeoutNowRequest{RPCHeader: p.header}, &hraft.TimeoutNowResponse{}),
	}
}

// says reports whether a node gave this reason for refusing a request. Only the
// text of it gets to the other side.
func says(err, reason error) bool { return err != nil && strings.Contains(err.Error(), reason.Error()) }

// What a node that is being added does with every kind of request: nothing before
// it is admitted, then what the leader of that day or a later one sends, and all
// of them once it has arrived, but still none from before.
func TestWhatAJoiningNodeAnswers(t *testing.T) {
	voter := &raftVoter{network: &memoryNetwork{}, cfg: Config{SelfID: "n1", BindAddr: "voter-n1", Waiting: true, HeartbeatMS: 60_000, ElectionMS: 60_000, LeaderLeaseMS: 60_000}}
	added := newcomer(t, []*raftVoter{voter}, "n1")
	other := newPeer(t, added)
	members := &hraft.Log{Index: 1, Term: 5, Type: hraft.LogConfiguration, Data: hraft.EncodeConfiguration(hraft.Configuration{
		Servers: []hraft.Server{{ID: "n9", Address: "voter-n9"}, {ID: "n1", Address: "voter-n1"}},
	})}

	for _, err := range append(other.elect(7), other.entries(7), other.entries(7, members), other.snapshot(7)) {
		if err == nil || says(err, errNoElections) || says(err, errEarlierTerm) {
			t.Errorf("before it is admitted: %v, want that nobody answers", err)
		}
	}

	added.Admit(5)
	added.Admit(4) // a leader that was deposed meanwhile
	for _, err := range []error{other.entries(4), other.entries(4, members), other.snapshot(4)} {
		if !says(err, errEarlierTerm) {
			t.Errorf("a leader from before: %v", err)
		}
	}
	for _, err := range other.elect(7) {
		if !says(err, errNoElections) {
			t.Errorf("an election: %v", err)
		}
	}
	if err := errors.Join(other.entries(5), other.entries(5, members)); err != nil {
		t.Errorf("the leader of today: %v", err)
	}
	if err := other.snapshot(6); err == nil || says(err, errEarlierTerm) || !strings.Contains(err.Error(), "unsupported snapshot version") {
		t.Errorf("a snapshot of the next leader: %v, want that Raft looks at it", err)
	}
	if at := added.Progress(); at.LastIndex != 1 || at.Term != 5 {
		t.Errorf("it is at %+v", at)
	}

	if err := added.Arrive(); err != nil {
		t.Fatal(err)
	}
	for _, err := range append(other.elect(7), other.entries(8)) {
		if err != nil {
			t.Errorf("after it has arrived: %v", err)
		}
	}
	for _, err := range append(other.elect(4)[:2], other.entries(4), other.snapshot(4)) {
		if !says(err, errEarlierTerm) {
			t.Errorf("from before, after it has arrived: %v", err)
		}
	}
}

// The first member of a cluster was its only voter once. When it is added again
// it reads that at the beginning of the log, and the leader falls silent before
// the rest is there. Two nodes get the same; the one that is being added waits.
func TestAJoiningNodeDoesNotElectItself(t *testing.T) {
	alone := &hraft.Log{Index: 1, Term: 1, Type: hraft.LogConfiguration, Data: hraft.EncodeConfiguration(hraft.Configuration{
		Servers: []hraft.Server{{ID: "n1", Address: "voter-n1"}},
	})}
	start := func(joining bool) *raftVoter {
		voter := &raftVoter{network: &memoryNetwork{}, cfg: Config{Waiting: joining, HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50}}
		n := newcomer(t, []*raftVoter{voter}, "n1")
		n.Admit(1)
		if err := newPeer(t, n).entries(1, alone); err != nil {
			t.Fatal(err)
		}
		return n
	}
	added, voter := start(true), start(false)
	wait.Until(t, wait.DefaultTimeout, "the one that is not being added to lead", voter.IsLeader)
	if added.IsLeader() || added.Progress().Term != 1 {
		t.Fatalf("a node that is being added leads a group of its past, at %+v", added.Progress())
	}
	if err := added.Arrive(); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, wait.DefaultTimeout, "it to lead once it has arrived", added.IsLeader)
}

// A node is admitted while the others are trying to reach it, and needs no
// restart. It gets the state, and after that it can lead.
func TestAJoiningNodeBecomesAMember(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 10)
	leader := leaderOf(t, voters)
	lost := leader.others(voters)[0]
	lost.stop(t)
	ctx := testContext(t)
	if _, err := leader.RemoveServer(ctx, lost.cfg.SelfID, 0); err != nil {
		t.Fatal(err)
	}
	lost.loseDisk(t)
	lost.start(t)
	if _, err := leader.AddNonvoter(ctx, lost.cfg.SelfID, lost.cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	lost.awaitAsked(t, func() bool { return lost.Progress().LastIndex != 0 })
	write(t, voters, 11, 20)
	if at := lost.Progress(); at.LastIndex != 0 {
		t.Fatalf("it has the log up to entry %d before it is admitted", at.LastIndex)
	}
	lost.Admit(leader.Progress().Term)
	lost.awaitState(t, written(20))
	if err := lost.Arrive(); err != nil {
		t.Fatal(err)
	}
	if _, err := leader.AddVoter(ctx, lost.cfg.SelfID, lost.cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	lost.leadAndPause(t, voters)()
	write(t, voters, 21, 25)
}

// Without a shared listener a group has one of its own, on an address that the
// others can reach. Until the node is admitted it hangs up on them, and in a
// cluster with certificates it asks for one from the first connection on.
func TestTheListenerOfAJoiningNode(t *testing.T) {
	t.Parallel()
	for name, security := range map[string]*Security{
		"in plaintext":      nil,
		"with certificates": newSecurity(t, pki.NewCA(t, "cluster"), io.Discard),
	} {
		t.Run(name, func(t *testing.T) {
			d := &DB{cfg: Config{BindAddr: "127.0.0.1:0", Security: security, Waiting: true}}
			trans, err := openHearing(d.cfg, &d.hearing, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = trans.Close() }()
			expectHangUp(t, string(trans.LocalAddr()))

			d.Admit(1)
			ask := func(security *Security) error {
				t.Helper()
				other, err := openTransport(Config{BindAddr: "127.0.0.1:0", Security: security})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = other.Close() }()
				return other.TimeoutNow("n1", trans.LocalAddr(), &hraft.TimeoutNowRequest{}, &hraft.TimeoutNowResponse{})
			}
			if err := ask(security); !says(err, errNoElections) {
				t.Errorf("a request of a member: %v", err)
			}
			if err := ask(nil); security != nil && (err == nil || says(err, errNoElections)) {
				t.Errorf("a request without a certificate was heard: %v", err)
			}
			for _, addr := range []string{string(trans.LocalAddr()), "0.0.0.0:0"} {
				if _, err := openHearing(Config{BindAddr: addr, Security: security, Waiting: true}, &hearing{}, 0); err == nil {
					t.Errorf("a group listens on %s", addr)
				}
			}
		})
	}
}

// expectHangUp fails unless whoever listens on addr closes a connection without a
// word.
func expectHangUp(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(wait.DefaultTimeout)); err != nil {
		t.Fatal(err)
	}
	var timeout net.Error
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Errorf("the connection to a node that waits: %v, want that it is closed", err)
	}
}
