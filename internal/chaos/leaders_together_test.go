//go:build chaos && unix

package chaos

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
)

// gatherTimeout bounds how long the shards may keep leaders on different nodes. The
// nodes wait ten seconds after the last election. The rest is for a machine so busy
// that it holds elections which nobody asked for.
const gatherTimeout = time.Minute

// One node leads every shard. It is killed, paused or shut down, and the shards elect
// their new leaders one by one, often on different nodes. One node has to lead them all
// again soon, and a shard must not move unless there was an election before.
func TestChaos_LeadersTogether(t *testing.T) {
	const shards = 4
	runPlan(t, plan{cluster: clusterSpec{shards: shards}, schedules: scheduleCommands, ordered: true, nemesis: func(s *scenario) {
		faults := []struct {
			name, end string
			do, undo  func(node string) error
		}{
			{"kill", "restart", s.cluster.Kill, s.cluster.Restart},
			{"pause", "resume", s.cluster.Pause, s.cluster.Resume},
			{"stop", "restart", s.cluster.Stop, s.cluster.Restart},
		}
		for round := 0; s.running(); round++ {
			leader := s.leaderOfEveryShard("round " + strconv.Itoa(round))
			if leader == "" {
				return
			}
			fault := faults[round%len(faults)]
			if !s.inject(fault.name, leader, true, func() error { return fault.do(leader) }) || !s.settle(fault.name+" "+leader) {
				return
			}
			// The two others have a majority. Sometimes the node is back only
			// after they have settled who leads.
			if s.rng.IntN(2) == 0 {
				s.dwell(5*raftElectionMS*time.Millisecond, 10*raftElectionMS*time.Millisecond)
			} else if s.leaderOfEveryShard(fault.name+" "+leader) == "" {
				return
			}
			if !s.inject(fault.end, leader, true, func() error { return fault.undo(leader) }) || !s.settle(fault.end+" "+leader) {
				return
			}
		}
		if s.leaderOfEveryShard("the last fault") != "" {
			s.checkHandovers(shards)
		}
	}})
}

// leaderOfEveryShard returns the node that leads every shard once there is one, or ""
// after recording a problem.
func (s *scenario) leaderOfEveryShard(after string) string {
	began := time.Now()
	// A node calls itself the leader on /readyz/raft only if it leads every shard.
	id, err := s.cluster.WaitLeader(gatherTimeout)
	if err != nil {
		s.problem("the shards keep their leaders on different nodes after %s: %v", after, err)
		return ""
	}
	s.t.Logf("%s leads every shard %s after %s", id, time.Since(began).Round(100*time.Millisecond), after)
	return id
}

// checkHandovers requires a reason for each shard that moved. A shard is handed over
// because it or the first one has elected another leader, so there are at least as many
// elections of the two. Shards that go to and fro have more handovers than that.
func (s *scenario) checkHandovers(shards int) {
	moves, err := s.cluster.handovers(shards)
	if err != nil {
		s.problem("%v", err)
		return
	}
	elections := make([]int, shards)
	for shard := range shards {
		// Every election and every handover begins a term.
		for _, id := range s.cluster.ids {
			term := metric.Scrape(s.t, s.cluster.nodes[id].url()).Total("codeq_raft_term", map[string]string{"shard": strconv.Itoa(shard)})
			elections[shard] = max(elections[shard], int(term)-moves[shard])
		}
	}
	s.t.Logf("handovers of each shard: %v, elections: %v", moves, elections)
	for shard := range shards {
		if moves[shard] > elections[shard]+elections[0] {
			s.problem("shard %d was handed over %d times, with %d elections of its own and %d of the first shard", shard, moves[shard], elections[shard], elections[0])
		}
	}
}

// handovers counts how often each shard was handed over since the scenario began. It
// reads the logs, because a node that was killed has lost its metrics.
func (c *Cluster) handovers(shards int) ([]int, error) {
	moves := make([]int, shards)
	for _, id := range c.ids {
		log, err := os.ReadFile(filepath.Join(c.nodes[id].dir, "node.log"))
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(log)) {
			if !strings.Contains(line, `"codeq_shard_handed_over"`) {
				continue
			}
			var entry struct {
				Shard *int `json:"shard"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Shard == nil || *entry.Shard >= shards {
				return nil, fmt.Errorf("%s logged a handover without its shard: %s", id, line)
			}
			moves[*entry.Shard]++
		}
	}
	return moves, nil
}
