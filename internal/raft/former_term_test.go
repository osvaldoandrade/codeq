package raft

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// The process of a leader stands still while the others elect another one and go
// on. When it runs again, the first it hears of the new term is a heartbeat, and a
// write that had passed the checks of its leadership a moment before reaches Raft
// after that heartbeat.
//
// hashicorp/raft handles a heartbeat beside its main loop, and gives an entry the
// term that the node knows when the entry is written, not the term the node leads
// in. Handled beside the loop, the heartbeat raises the term while the loop of the
// leader still waits for work, and the write goes into the log of the former
// leader under the term of the next one. The entries that the next leader sends
// then look like copies of it, because an index and a term name one entry. The
// node keeps its own, applies it, and has a state that no other node has.
func TestAFormerLeaderWritesNothingUnderTheNextTerm(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 10)
	former := voters[0]
	former.stop(t)
	former.cfg.HeartbeatMS, former.cfg.ElectionMS, former.cfg.LeaderLeaseMS = 60_000, 60_000, 60_000
	former.start(t)
	resume := former.leadAndPause(t, voters)
	rest := former.others(voters)
	write(t, rest, 11, 20)
	next := leaderOf(t, rest)

	// Of what the next leader sends, only the heartbeats arrive, and what the
	// others answer the former leader stays on its way. So the heartbeat is all
	// that tells it of the term.
	former.network.starve(former.cfg.BindAddr)
	arrive := former.network.hold(t, former.cfg.BindAddr, rest[0].cfg.BindAddr, rest[1].cfg.BindAddr)
	resume()
	wait.Until(t, wait.DefaultTimeout, "the heartbeat of the next leader to reach the former one", func() bool {
		return former.LeadershipEpoch() == next.LeadershipEpoch()
	})

	b := former.Batch()
	defer b.Close()
	if err := numbered(b, 99); err != nil {
		t.Fatal(err)
	}
	// DB checks who leads before it hands a write to Raft, and the heartbeat can
	// come between the two. Here it has come.
	if err := former.raft.Apply(bytes.Clone(b.Repr()), 5*time.Second).Error(); err == nil {
		t.Fatal("the write of the former leader counts, and nobody else has it")
	}

	// The next leader would wait ten seconds for the answer to the entries that
	// were lost on their way. A new start of the former leader breaks the
	// connection, and its log is what it was.
	arrive()
	former.stop(t)
	former.network.starve("")
	former.start(t)
	write(t, rest, 21, 25)
	for _, v := range voters {
		v.awaitState(t, written(25))
	}
}

// The first heartbeat of a term goes to the main loop of Raft, which may have to
// end a leadership for it. Once the loop has answered one, the others of that term
// and of earlier ones take the short way, where no busy loop holds them up. So do
// those of the term that the node started in.
func TestOnlyAHeartbeatOfANewTermWaitsForTheMainLoop(t *testing.T) {
	inner := &handlerOf{}
	s := &sieve{networkTransport: inner, hears: func(any) error { return nil }, requests: make(chan hraft.RPC), closed: make(chan struct{})}
	s.settled.Store(5)
	short := 0
	s.SetHeartbeatHandler(func(beat hraft.RPC) {
		short++
		beat.Respond(&hraft.AppendEntriesResponse{}, nil)
	})
	// send hands over a heartbeat as its connection does, and reports whether the
	// main loop got it. The loop answers with failed.
	send := func(term uint64, failed error) (throughTheLoop bool) {
		t.Helper()
		answers, handled := make(chan hraft.RPCResponse, 1), make(chan struct{})
		go func() {
			defer close(handled)
			inner.handle(hraft.RPC{Command: heartbeat("leader", term), RespChan: answers})
		}()
		select {
		case request := <-s.requests:
			throughTheLoop = true
			request.Respond(&hraft.AppendEntriesResponse{Term: term}, failed)
			<-handled
		case <-handled:
		}
		if len(answers) != 1 {
			t.Fatalf("a heartbeat of term %d has %d answers, want 1", term, len(answers))
		}
		return throughTheLoop
	}

	for _, beat := range []struct {
		term   uint64
		failed error
		loop   bool
	}{
		{term: 5},
		{term: 7, failed: errors.New("the loop did not look at it"), loop: true},
		{term: 7, loop: true}, // nothing says yet that Raft knows the term
		{term: 7},
		{term: 6},
		{term: 9, loop: true},
		{term: 8},
		{term: 9},
	} {
		if got := send(beat.term, beat.failed); got != beat.loop {
			t.Fatalf("a heartbeat of term %d went through the main loop: %v, want %v", beat.term, got, beat.loop)
		}
	}
	if short != 5 {
		t.Fatalf("%d heartbeats took the short way, want 5", short)
	}

	// A node that closes leaves no connection waiting for its main loop.
	if err := s.Close(); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("close: %v, want the error of the transport", err)
	}
	inner.handle(hraft.RPC{Command: heartbeat("leader", 10), RespChan: make(chan hraft.RPCResponse, 1)})
}
