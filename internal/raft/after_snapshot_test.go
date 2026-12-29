package raft

import (
	"errors"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// A leader that gets no answer to the first entries after a snapshot sends them
// again. The voter has them by then, and in its log nothing is left of the entry
// before them.
func TestAVoterTakesTheEntriesAfterASnapshotAgain(t *testing.T) {
	for _, restarts := range []bool{false, true} {
		name := "the connection breaks"
		if restarts {
			name = "the voter restarts"
		}
		t.Run(name, func(t *testing.T) {
			voters := startVoters(t, 3, false)
			write(t, voters, 1, 5)
			leader := leaderOf(t, voters)
			behind := leader.others(voters)[0]
			behind.awaitState(t, written(5))
			behind.stop(t)
			write(t, voters, 6, 100)
			for _, v := range voters {
				if v == behind {
					continue
				}
				v.awaitState(t, written(100))
				// With one entry left in the log, only a snapshot brings the rest.
				cfg := v.raft.ReloadableConfig()
				cfg.TrailingLogs = 1
				if err := errors.Join(v.raft.ReloadConfig(cfg), v.Snapshot()); err != nil {
					t.Fatal(err)
				}
			}
			write(t, voters, 101, 110)

			given, lose := behind.network.loseAnswer(behind.cfg.BindAddr)
			defer lose()
			behind.start(t)
			select {
			case <-given:
			case <-time.After(wait.DefaultTimeout):
				t.Fatal("the voter did not get the first entries after the snapshot")
			}
			if got := behind.network.snapshots(behind.cfg.BindAddr); got != 1 {
				t.Fatalf("the voter got %d snapshots before the first entries, want 1", got)
			}
			if restarts {
				behind.stop(t)
				behind.start(t)
			}
			lose()

			write(t, voters, 111, 120)
			behind.awaitState(t, written(120))
			if got := behind.network.snapshots(behind.cfg.BindAddr); got != 1 {
				t.Errorf("the voter got %d snapshots, want 1", got)
			}
		})
	}
}

// A snapshot that a node has on its disk says nothing about its state. Here it could
// be one that the node was not able to load.
func TestNoEntriesFollowASnapshotThatIsNotLoaded(t *testing.T) {
	voter := &raftVoter{network: &memoryNetwork{}, cfg: Config{SelfID: "n1", BindAddr: "voter-n1", HeartbeatMS: 60_000, ElectionMS: 60_000, LeaderLeaseMS: 60_000}}
	follower := newcomer(t, []*raftVoter{voter}, "n1")
	leader := newPeer(t, follower)
	log := history{}.extend(5, 30)
	if err := leader.entries(5, log[:10]...); err != nil {
		t.Fatal(err)
	}
	sink, err := follower.snaps.Create(hraft.SnapshotVersionMax, 20, 5, hraft.Configuration{}, 1, nil)
	if err == nil {
		err = sink.Close()
	}
	if err != nil {
		t.Fatal(err)
	}

	var answer hraft.AppendEntriesResponse
	err = leader.AppendEntries("n1", leader.target, &hraft.AppendEntriesRequest{
		RPCHeader: leader.header, Term: 5, PrevLogEntry: 20, PrevLogTerm: 5, Entries: log[20:], LeaderCommitIndex: 30,
	}, &answer)
	if err != nil || answer.Success {
		t.Fatalf("a node with 10 entries took the ones from 21 on: %+v, %v", answer, err)
	}
	if last := follower.raft.LastIndex(); last != 10 {
		t.Fatalf("the log goes up to entry %d, want 10", last)
	}
}
