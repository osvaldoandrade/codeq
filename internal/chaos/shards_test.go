//go:build chaos && unix

package chaos

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// The core faults against a cluster with several shards. Every shard is a Raft
// group of its own on the one port of a node, so after a fault each of them
// elects a leader, often on different nodes, and each has to take writes again.
// The scenarios with one shard cannot show a shard that is left without a
// leader, a write that goes to the leader of another shard, or what one shard
// applies turning up in another.

// TestChaos_Shards runs the faults of the scenarios with one shard, one after
// the other, on a cluster with three. The node they are aimed at is the one that
// leads most shards at that moment, or one that leads none.
func TestChaos_Shards(t *testing.T) {
	const shards = 3
	runPlan(t, plan{cluster: clusterSpec{shards: shards}, schedules: scheduleCommands, ordered: true, fanout: true, nemesis: func(s *scenario) {
		if !s.pauseUnderOneLeader() {
			return
		}
		for round := 0; s.running(); round++ {
			busiest, idle := s.busiest()
			if busiest == "" {
				return
			}
			var ok bool
			switch round % 6 {
			case 0:
				ok = s.shardFault("kill", "restart", busiest, s.cluster.Kill, s.cluster.Restart, 500*time.Millisecond, 1500*time.Millisecond)
			case 1:
				ok = s.shardCut(busiest)
			case 2:
				ok = s.shardFault("pause", "resume", busiest, s.cluster.Pause, s.cluster.Resume, 5*raftElectionMS*time.Millisecond, 10*raftElectionMS*time.Millisecond)
			case 3:
				// A node that leads nothing is down while the others write, and has
				// to get all of it afterwards, for every shard.
				finished := s.finishedSoFar()
				ok = s.shardFault("kill", "restart", idle, s.cluster.Kill, s.cluster.Restart, 3*time.Second, 5*time.Second) && s.awaitCaughtUp(idle, finished)
			case 4:
				ok = s.shardOneWay(busiest, s.pick(s.cluster.Others(busiest)))
			default:
				ok = s.inject("restart", busiest, true, func() error { return s.cluster.Restart(busiest) }) && s.settleShards("restart "+busiest)
			}
			if !ok {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	}})
}

// shardFault does something to a node, waits until every shard takes writes
// without it, leaves it so for a time, undoes it and waits again.
func (s *scenario) shardFault(name, end, node string, do, undo func(string) error, low, high time.Duration) bool {
	if !s.inject(name, node, true, func() error { return do(node) }) || !s.settleShards(name+" "+node) {
		return false
	}
	s.dwell(low, high)
	return s.inject(end, node, true, func() error { return undo(node) }) && s.settleShards(end+" "+node)
}

// shardCut cuts a node off from the two others, which have to elect a leader
// for every shard that it led.
func (s *scenario) shardCut(node string) bool {
	rest := s.cluster.Others(node)
	target := fmt.Sprintf("%s | %s,%s", node, rest[0], rest[1])
	if !s.inject("partition", target, true, func() error { s.cluster.Partition([]string{node}, rest); return nil }) || !s.settleShards("partition "+target) {
		return false
	}
	s.dwell(1*time.Second, 2500*time.Millisecond)
	return s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) && s.settleShards("heal "+target)
}

// shardOneWay stalls what one node sends to another, and then what it hears
// from it. Both still reach the third node.
func (s *scenario) shardOneWay(node, other string) bool {
	for _, link := range [][2]string{{node, other}, {other, node}} {
		target := link[0] + " -/-> " + link[1]
		if !s.inject("partition-one-way", target, true, func() error { s.cluster.PartitionOneWay(link[0], link[1]); return nil }) || !s.settleShards("partition-one-way "+target) {
			return false
		}
		s.dwell(1*time.Second, 2*time.Second)
		if !s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) || !s.settleShards("heal "+target) {
			return false
		}
	}
	return true
}

// busiest returns the node that leads most shards, and one that leads the
// fewest, as the nodes that run say themselves. It waits until every shard has a
// leader. It returns "" after recording a problem.
func (s *scenario) busiest() (most, fewest string) {
	deadline := time.Now().Add(leaderTimeout)
	for {
		led, shards := s.cluster.ledShards()
		if shards == max(1, s.cluster.shards) {
			for _, id := range s.cluster.ids {
				if most == "" || led[id] > led[most] {
					most = id
				}
			}
			for _, id := range s.cluster.Others(most) {
				if fewest == "" || led[id] < led[fewest] {
					fewest = id
				}
			}
			return most, fewest
		}
		if time.Now().After(deadline) {
			s.problem("%d of %d shards have a leader %s after the last fault: %v", shards, max(1, s.cluster.shards), leaderTimeout, led)
			return "", ""
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ledShards asks every node that runs which shards it leads, and returns how
// many each leads and how many shards have a leader.
func (c *Cluster) ledShards() (led map[string]int, shards int) {
	led = map[string]int{}
	has := map[int]bool{}
	for _, id := range c.ids {
		if !c.nodes[id].serving() {
			continue
		}
		status, body, err := c.get(id, "/v1/codeq/raft/status", producerToken, 2*time.Second)
		if err != nil || status != 200 {
			continue
		}
		var answer struct {
			Groups []struct {
				ShardIdx int  `json:"shardIdx"`
				IsLeader bool `json:"isLeader"`
			} `json:"groups"`
		}
		if json.Unmarshal(body, &answer) != nil {
			continue
		}
		for _, g := range answer.Groups {
			if g.IsLeader {
				led[id]++
				has[g.ShardIdx] = true
			}
		}
	}
	return led, len(has)
}
