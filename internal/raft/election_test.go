package raft

import (
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// Raft sends each of these requests once. A member that has restarted has ended the
// connection that the last one went over, and the next has to reach it all the same.
func TestTheRequestsOfAnElectionReachAMemberThatHasRestarted(t *testing.T) {
	const id, address = "n2", "voter-2"
	requests := map[string]func(networkTransport) error{
		"a pre-vote": func(trans networkTransport) error {
			return trans.RequestPreVote(id, address, &hraft.RequestPreVoteRequest{Term: 1}, &hraft.RequestPreVoteResponse{})
		},
		"a vote": func(trans networkTransport) error {
			return trans.RequestVote(id, address, &hraft.RequestVoteRequest{Term: 1}, &hraft.RequestVoteResponse{})
		},
		"an election at once": func(trans networkTransport) error {
			return trans.TimeoutNow(id, address, &hraft.TimeoutNowRequest{}, &hraft.TimeoutNowResponse{})
		},
	}
	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			network := &memoryNetwork{}
			trans, err := openTransport(Config{SelfID: "n1", StreamLayer: network.join("voter-1")})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = trans.Close() })
			for start := range 3 {
				member := startScriptedVoter(t, network.join(address))
				if err := request(trans); err != nil {
					t.Fatalf("after %d restarts: %v", start, err)
				}
				_ = member.trans.Close()
			}
		})
	}
}

// A node that has led has connections to the others. When it leads again after both
// have restarted, it needs a vote of one of them for that, at the first attempt.
func TestTheLeadershipArrivesAfterTheOthersHaveRestarted(t *testing.T) {
	voters := startVoters(t, 3, false)
	first := leaderOf(t, voters)
	heir, second := first.others(voters)[0], first.others(voters)[1]
	// From here on nobody stands for election unless it is asked to. Another election
	// would hide that the first one has failed.
	settings := heir.raft.ReloadableConfig()
	settings.HeartbeatTimeout, settings.ElectionTimeout = time.Minute, time.Minute
	if err := heir.raft.ReloadConfig(settings); err != nil {
		t.Fatal(err)
	}
	restart := func(v, leader *raftVoter) {
		t.Helper()
		v.stop(t)
		v.cfg.HeartbeatMS, v.cfg.ElectionMS, v.cfg.LeaderLeaseMS = 60_000, 60_000, 60_000
		v.start(t)
		wait.Until(t, wait.DefaultTimeout, v.cfg.SelfID+" to follow "+leader.cfg.SelfID, func() bool {
			id, _ := v.LeaderInfo()
			return id == leader.cfg.SelfID && v.Progress().LastIndex >= leader.Progress().LastIndex
		})
	}

	// The first election ended term 1, so a request of that term changes nothing. It
	// leaves the heir with the connections of a node that has led.
	for _, v := range []*raftVoter{first, second} {
		if err := heir.trans.AppendEntries(hraft.ServerID(v.cfg.SelfID), hraft.ServerAddress(v.cfg.BindAddr), &hraft.AppendEntriesRequest{
			RPCHeader: hraft.RPCHeader{ProtocolVersion: hraft.ProtocolVersionMax, ID: []byte(heir.cfg.SelfID), Addr: []byte(heir.cfg.BindAddr)}, Term: 1,
		}, &hraft.AppendEntriesResponse{}); err != nil {
			t.Fatalf("%s asks %s: %v", heir.cfg.SelfID, v.cfg.SelfID, err)
		}
	}
	restart(second, first)
	if err := first.TransferLeadership(testContext(t), second.cfg.SelfID); err != nil {
		t.Fatalf("the first transfer: %v", err)
	}
	restart(first, second)
	if err := second.TransferLeadership(testContext(t), heir.cfg.SelfID); err != nil {
		t.Fatal(err)
	}
	write(t, voters, 1, 5)
}
