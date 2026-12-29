//go:build chaos && unix

package chaos

import (
	"flag"
	"fmt"
	"slices"
	"testing"
	"time"
)

var flagSoak = flag.Duration("chaos.soak", 0, "how long the soak runs: rounds of -chaos.duration, each on a new cluster and with faults picked at random (0: the soak is skipped)")

// failedRounds is how many rounds of a soak may fail before it ends: each of
// them keeps its files, and three are enough to look at.
const failedRounds = 3

// TestChaos_Soak runs for hours what the other scenarios run for seconds. It is
// a row of rounds. Each starts a new cluster, with one shard and with three in
// turn, and picks its faults at random from all that the harness has, for as
// long as -chaos.duration says: long enough for a round to see Raft snapshots,
// the log cut behind them and the store compacted, which the short scenarios
// never do. Each round is checked like a scenario of its own, with a seed of
// its own.
//
// A round ends with its cluster, so nothing here keeps one cluster for hours.
func TestChaos_Soak(t *testing.T) {
	if *flagSoak <= 0 {
		t.Skip("the soak runs only when it is told for how long: -chaos.soak (make test-chaos-soak)")
	}
	var volumes []string
	if *flagVolumes != "" {
		volumes = smallVolumes(t)
	}
	started, failed := time.Now(), 0
	for round := 1; time.Since(started) < *flagSoak && failed < failedRounds; round++ {
		seed := *flagSeed + uint64(round)
		spec := clusterSpec{volumes: volumes}
		if volumes != nil {
			spec.env = guarded
		}
		if seed%2 == 0 {
			// Three shards, and little of the log behind a snapshot, so that a
			// node that is down when one is written has to be sent it.
			spec.shards, spec.env = 3, slices.Concat(spec.env, short)
		}
		again := fmt.Sprintf("go test -tags chaos -count=1 ./internal/chaos -run '^TestChaos_Soak$' -chaos.soak=1ns -chaos.seed=%d -chaos.duration=%s", seed-1, *flagDuration)
		if volumes != nil {
			again += " -chaos.volumes=..."
		}
		if !t.Run(fmt.Sprintf("round-%d", round), func(t *testing.T) {
			runPlan(t, plan{cluster: spec, seed: seed, again: again, schedules: scheduleCommands, ordered: true, fanout: true, nemesis: anyFault})
		}) {
			failed++
		}
	}
	t.Logf("the soak ran for %s", time.Since(started).Round(time.Second))
}

// anyFault picks one fault after the other at random. The node it is aimed at
// is the one that leads most shards, or one that leads the fewest.
//
// One fault is not picked: when a third of a round with several shards is over,
// a node is left down until the others can only send it snapshots, and killed
// while they come in. That takes minutes in which nothing else may restart the
// others, so it comes once, and only in a round that is long enough.
func anyFault(s *scenario) {
	if !s.pauseUnderOneLeader() {
		return
	}
	behind := s.cluster.shards > 1 && *flagDuration >= snapshotRound
	for s.running() {
		busiest, idle := s.busiest()
		if busiest == "" {
			return
		}
		if behind && time.Until(s.deadline) < *flagDuration*2/3 {
			behind = false
			if !s.behindASnapshot(s.pick(s.cluster.ids)) {
				return
			}
			continue
		}
		faults := []func() bool{
			func() bool {
				return s.shardFault("kill", "restart", busiest, s.cluster.Kill, s.cluster.Restart, 500*time.Millisecond, 1500*time.Millisecond)
			},
			func() bool { return s.shardCut(busiest) },
			func() bool {
				return s.shardFault("pause", "resume", busiest, s.cluster.Pause, s.cluster.Resume, 5*raftElectionMS*time.Millisecond, 10*raftElectionMS*time.Millisecond)
			},
			func() bool {
				return s.shardFault("pause", "resume", idle, s.cluster.Pause, s.cluster.Resume, 5*raftElectionMS*time.Millisecond, 10*raftElectionMS*time.Millisecond)
			},
			func() bool {
				finished := s.finishedSoFar()
				return s.shardFault("kill", "restart", idle, s.cluster.Kill, s.cluster.Restart, 3*time.Second, 5*time.Second) && s.awaitCaughtUp(idle, finished)
			},
			func() bool { return s.shardOneWay(busiest, s.pick(s.cluster.Others(busiest))) },
			func() bool { return s.slowLink(busiest, s.pick(s.cluster.Others(busiest))) },
			func() bool {
				node := s.pick(s.cluster.ids)
				return s.inject("restart", node, true, func() error { return s.cluster.Restart(node) }) && s.settleShards("restart "+node)
			},
			func() bool { return s.killWhileItStarts(s.pick(s.cluster.ids)) },
		}
		// What follows needs one node that leads everything: its volume decides
		// about new tasks, and a change of the members is asked of it.
		if leaders := s.cluster.leaders(s.cluster.ids); len(leaders) == 1 {
			leader := leaders[0]
			if s.cluster.nodes[leader].volume != "" {
				faults = append(faults,
					func() bool { return s.fillAboveTheThreshold(leader) },
					func() bool { return s.fillAboveTheThreshold(leader, s.pick(s.cluster.Others(leader))) },
					func() bool { return s.fillToTheBrim(leader) },
				)
			}
			faults = append(faults, func() bool {
				node := s.pick(s.cluster.ids)
				rest := s.cluster.Others(node)
				return s.removeBehindItsBack(node, rest) && s.replaceDuringACut(s.rng.IntN(3), node, rest)
			}, func() bool {
				// What the last time left is ended now that one node leads
				// everything.
				s.betweenRounds()
				return s.publishWhileAway(leaderAways[s.rng.IntN(len(leaderAways))], leader)
			})
		}
		if !faults[s.rng.IntN(len(faults))]() {
			return
		}
		s.dwell(500*time.Millisecond, 3*time.Second)
	}
}

// slowLink delays what two nodes send each other, and ends the delay.
func (s *scenario) slowLink(node, other string) bool {
	const slow = 200 * time.Millisecond
	target := fmt.Sprintf("%s <-> %s %s", node, other, slow)
	if !s.inject("latency", target, true, func() error {
		s.cluster.Latency(node, other, slow)
		s.cluster.Latency(other, node, slow)
		return nil
	}) || !s.settleShards("latency "+target) {
		return false
	}
	s.dwell(1500*time.Millisecond, 3*time.Second)
	return s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) && s.settleShards("heal "+target)
}
