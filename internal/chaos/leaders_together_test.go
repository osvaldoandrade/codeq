//go:build chaos && unix

package chaos

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
)

// gatherTimeout bounds how long the shards may keep leaders on different nodes. The
// nodes wait three seconds after the last election. The rest is for a machine so busy
// that it holds elections which nobody asked for.
const gatherTimeout = time.Minute

// One node leads every shard. It is killed, paused or shut down, and the shards elect
// their new leaders one by one, often on different nodes. One node has to lead them all
// again soon, and a shard must not move without a reason: an election before, or the
// stop of the node that led it.
func TestChaos_LeadersTogether(t *testing.T) {
	const shards = 4
	runPlan(t, plan{cluster: clusterSpec{shards: shards}, schedules: scheduleCommands, ordered: true, fanout: true, nemesis: func(s *scenario) {
		faults := []struct {
			name, end string
			do, undo  func(node string) error
		}{
			{"kill", "restart", s.cluster.Kill, s.cluster.Restart},
			{"pause", "resume", s.cluster.Pause, s.cluster.Resume},
			{"stop", "restart", s.cluster.Stop, s.cluster.Restart},
		}
		for round := 0; s.running(); round++ {
			leader := s.leaderThroughAPause("round " + strconv.Itoa(round))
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
		if s.leaderThroughAPause("the last fault") != "" {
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

// leaderThroughAPause returns the node that leads every shard, once the operator has kept
// a queue paused for some time under it, or "" after recording a problem. The checker
// looks at no other pause of a cluster with several shards, so a run without one would say
// nothing about them.
func (s *scenario) leaderThroughAPause(after string) string {
	deadline := time.Now().Add(gatherTimeout)
	for {
		leader := s.leaderOfEveryShard(after)
		if leader == "" || s.recordOneLeader(leader, deadline) {
			return leader
		}
		if time.Now().After(deadline) {
			s.problem("no queue was paused while one node led every shard after %s", after)
			return ""
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// recordOneLeader records for the checker how long a node leads every shard: from the
// moment when that is certain until the operator has paused a queue, and a random time
// longer, so that the next fault finds some queues paused as well. It reports whether
// there was a pause and the node still leads. An election that no fault explains, on a
// slow machine, ends the time too.
func (s *scenario) recordOneLeader(leader string, deadline time.Time) bool {
	// The time for the operator is not taken from the time for the faults.
	defer func(began time.Time) { s.deadline = s.deadline.Add(time.Since(began)) }(time.Now())
	terms, err := s.leadsEveryShard(leader)
	if err != nil {
		s.t.Logf("%s does not lead every shard any more: %v", leader, err)
		return false
	}
	certain := time.Now()
	led := Op{Kind: KindOneLeader, Client: "nemesis", Node: leader, Start: certain, End: certain}
	paused, end := false, deadline
	for {
		// If a majority is in the old terms after this moment, no other node had
		// been elected by then.
		now := time.Now()
		if !s.cluster.majorityIn(terms) {
			s.t.Logf("%s led every shard for %s, until an election without a fault or until a majority did not answer", leader, led.End.Sub(led.Start))
			paused = false
			break
		}
		led.End = now
		if !paused && s.pausedBetween(led.Start, led.End) {
			paused, end = true, now.Add(between(s.rng, 0, 3*time.Second))
		}
		if !now.Before(end) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if led.End.After(led.Start) {
		s.history.Append(led)
	}
	return paused
}

// pausedBetween reports whether a queue was paused for some time between two instants. A
// whole pause of the operator always is enough.
func (s *scenario) pausedBetween(from, to time.Time) bool {
	return slices.ContainsFunc(pausesDuring(heldPauses(s.history.Ops()), from, to), func(h heldPause) bool {
		return h.to.Sub(h.from) >= shortestPause
	})
}

// unusedCommand is a queue that no client uses. Its pause is not in the history, where the
// checker would take it for one of the operator's.
const unusedCommand = "chaos-unused"

// leadsEveryShard returns the terms of the shards if a node leads them all. Then it also
// has every pause that another leader has answered, and none of its claims is left from
// the time before.
func (s *scenario) leadsEveryShard(node string) (string, error) {
	terms, err := s.cluster.terms(node)
	if err != nil {
		return "", err
	}
	if len(s.cluster.leaders([]string{node})) == 0 {
		return "", errors.New("its peers do not confirm it")
	}
	// The leader answers a pause once its store has what the leaders before it
	// committed and the claims that had a task in hand are done, on every shard.
	if ans := s.api.send(node, http.MethodPost, queuePath(unusedCommand, "pause"), producerToken, nil, requestTimeout); ans.outcome() != Ack {
		return "", fmt.Errorf("it paused no queue: status %d: %s", ans.status, ans.reason())
	}
	now, err := s.cluster.terms(node)
	if err == nil && now != terms {
		err = errors.New("there was an election meanwhile")
	}
	return terms, err
}

// majorityIn reports whether most of the nodes are in the given terms. As long as they
// are, no shard has a leader of a later term, because that one needs their votes.
func (c *Cluster) majorityIn(terms string) bool {
	same := 0
	for _, id := range c.ids {
		if now, err := c.terms(id); err == nil && now == terms {
			same++
		}
	}
	return same > len(c.ids)/2
}

// terms returns the Raft term of every shard on a node, as the metrics write them.
func (c *Cluster) terms(id string) (string, error) {
	status, body, err := c.get(id, "/metrics", "", 3*time.Second)
	if err != nil {
		return "", err
	}
	var terms strings.Builder
	for line := range strings.Lines(string(body)) {
		if strings.HasPrefix(line, "codeq_raft_term{") {
			terms.WriteString(line)
		}
	}
	if terms.Len() == 0 {
		return "", fmt.Errorf("the metrics of %s have no terms: status %d", id, status)
	}
	return terms.String(), nil
}

// checkHandovers requires a reason for each shard that moved. A shard is handed over
// because it or the first one has elected another leader. A node that is told to stop
// hands its shards over too, without an election (docs/cluster-operations.md, "Stop a
// node"); the scenario stops a node in one round of three, and the two other rounds end
// with an election of every shard. So there are still at least as many elections of the
// two as handovers. Shards that go to and fro have more handovers than that.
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
