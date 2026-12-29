//go:build chaos && unix

package chaos

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every scenario keeps a majority of nodes running and connected at all
// times, so the cluster is expected to accept writes again after each step,
// not only after the last heal.

// The leader is killed with SIGKILL again and again while clients write.
// Each kill forces an election among the two survivors; the killed node
// comes back with whatever its disk holds and has to catch up.
func TestChaos_KillLeader(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for s.running() {
			leader := s.leader()
			if leader == "" || !s.inject("kill", leader, true, func() error { return s.cluster.Kill(leader) }) || !s.settle("kill "+leader) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
			if !s.inject("restart", leader, true, func() error { return s.cluster.Restart(leader) }) || !s.settle("restart "+leader) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

// The leader is cut off from both followers. It can no longer commit, the
// two followers elect one of themselves, and after the heal the old leader
// has to give up whatever it accepted alone.
func TestChaos_PartitionLeader(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for s.running() {
			leader := s.leader()
			if leader == "" {
				return
			}
			majority := s.cluster.Others(leader)
			target := leader + " | " + strings.Join(majority, ",")
			if !s.inject("partition", target, true, func() error {
				s.cluster.Partition([]string{leader}, majority)
				// The majority must elect one of its own. If the isolated
				// node still led with a quorum, the cut would have cut nothing.
				_, err := s.cluster.WaitLeaderAmong(majority, *flagRecovery)
				return err
			}) || !s.settle("partition "+target) {
				return
			}
			s.dwell(1*time.Second, 2500*time.Millisecond)
			if !s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) || !s.settle("heal") {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

// One link between the leader and one follower is degraded, a different way
// each round: the follower stops hearing the leader, the leader stops
// hearing the follower, or the link becomes slow in both directions. The
// leader keeps its quorum through the other follower in every case.
func TestChaos_OneWayPartition(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for round := 0; s.running(); round++ {
			leader := s.leader()
			if leader == "" {
				return
			}
			follower := s.pick(s.cluster.Others(leader))
			name, target, degrade := oneWayFault(s, round, leader, follower)
			if !s.inject(name, target, true, func() error { degrade(); return nil }) || !s.settle(name+" "+target) {
				return
			}
			s.dwell(1500*time.Millisecond, 3*time.Second)
			if !s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) || !s.settle("heal") {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

func oneWayFault(s *scenario, round int, leader, follower string) (name, target string, degrade func()) {
	switch round % 3 {
	case 0:
		return "partition-one-way", leader + " -/-> " + follower, func() { s.cluster.PartitionOneWay(leader, follower) }
	case 1:
		return "partition-one-way", follower + " -/-> " + leader, func() { s.cluster.PartitionOneWay(follower, leader) }
	default:
		const slow = 200 * time.Millisecond
		return "latency", fmt.Sprintf("%s <-> %s %s", leader, follower, slow), func() {
			s.cluster.Latency(leader, follower, slow)
			s.cluster.Latency(follower, leader, slow)
		}
	}
}

// A follower is stopped with SIGSTOP for several election timeouts and then
// continued. It wakes up believing no time has passed, with requests in its
// sockets from before the pause.
func TestChaos_PauseFollower(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for s.running() {
			leader := s.leader()
			if leader == "" {
				return
			}
			follower := s.pick(s.cluster.Others(leader))
			if !s.inject("pause", follower, true, func() error { return s.cluster.Pause(follower) }) || !s.settle("pause "+follower) {
				return
			}
			// The election timeout is 300 ms; the pause lasts five to ten.
			s.dwell(5*raftElectionMS*time.Millisecond, 10*raftElectionMS*time.Millisecond)
			if !s.inject("resume", follower, true, func() error { return s.cluster.Resume(follower) }) || !s.settle("resume "+follower) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

// The leader is stopped with SIGSTOP for several election timeouts and then
// continued. The others elect a leader meanwhile and go on. The former leader
// wakes up believing that it leads, with requests in its sockets that it would
// answer from a store that is behind: a create with the deduplication key of
// a task that has finished since, a cancel of a task it has never seen (#884).
func TestChaos_PauseLeader(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for s.running() {
			leader := s.leader()
			if leader == "" {
				return
			}
			if !s.inject("pause", leader, true, func() error { return s.cluster.Pause(leader) }) || !s.settle("pause "+leader) {
				return
			}
			// Long enough for the others to elect a leader and to work with it.
			s.dwell(5*raftElectionMS*time.Millisecond, 10*raftElectionMS*time.Millisecond)
			if !s.inject("resume", leader, true, func() error { return s.cluster.Resume(leader) }) || !s.settle("resume "+leader) {
				return
			}
			s.dwell(200*time.Millisecond, 600*time.Millisecond)
		}
	})
}

// Every node in turn is shut down with SIGTERM and started again, as a
// rolling restart does, while clients write. A node that is told to stop hands
// its shards over before it goes and passes on what still reaches it, so a
// client that sends a create again after a failure does not fail a second time.
func TestChaos_RestartLoop(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for round := 0; s.running(); round++ {
			id := s.cluster.ids[round%len(s.cluster.ids)]
			if !s.inject("restart", id, true, func() error { return s.cluster.Restart(id) }) || !s.settle("restart "+id) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
		s.expectNoCreateFailedTwice()
	})
}

// expectNoCreateFailedTwice requires that no create failed twice in a row. It is
// for a scenario in which a node only ever leaves in order, one at a time: there
// is a leader at every moment, and every node that runs can reach it. A node that
// is down refuses the connection, which sends the client to another node; that it
// asked a node that was down says nothing about the cluster, so such an attempt is
// the first failure of a create and never its second.
func (s *scenario) expectNoCreateFailedTwice() {
	ops := s.history.Ops()
	slices.SortStableFunc(ops, func(a, b Op) int { return a.Start.Compare(b.Start) })
	failed := map[string]*Op{}
	twice, example := 0, ""
	for i := range ops {
		op := &ops[i]
		if op.Kind != KindCreate || op.Logical == "" {
			continue
		}
		if !op.Outcome.Again() {
			delete(failed, op.Logical)
			continue
		}
		first := failed[op.Logical]
		if first == nil {
			failed[op.Logical] = op
			continue
		}
		if op.Error == connectionRefused {
			continue
		}
		twice++
		if example == "" {
			example = fmt.Sprintf("create %s of %s: %d %q from %s at %s, then %d %q from %s at %s",
				op.Logical, op.Client, first.Status, first.Error, first.Node, stamp(first.Start), op.Status, op.Error, op.Node, stamp(op.Start))
		}
	}
	if twice > 0 {
		s.problem("%d creates failed twice in a row although no node was lost, only stopped in order; for example %s", twice, example)
	}
}

// A node is killed while it starts, several times in a row: in the middle of
// reading its log, of looking for the leader, of catching up. Each start finds
// what the one before it left behind. Then the node is let be, and has to come
// back with everything that the others acknowledged meanwhile.
func TestChaos_KillBeforeReady(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for round := 0; s.running(); round++ {
			leader := s.leader()
			if leader == "" {
				return
			}
			node := leader
			if round%2 == 1 {
				node = s.pick(s.cluster.Others(leader))
			}
			if !s.killWhileItStarts(node) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

// killWhileItStarts kills a node, starts it and kills it again two to five times
// before it can be ready, and then lets it start and catch up.
func (s *scenario) killWhileItStarts(node string) bool {
	if !s.inject("kill", node, true, func() error { return s.cluster.Kill(node) }) || !s.settleShards("kill "+node) {
		return false
	}
	for starts := 2 + s.rng.IntN(4); starts > 0; starts-- {
		// From before it has opened its store to about when it is ready.
		after := between(s.rng, 10*time.Millisecond, 1500*time.Millisecond)
		if !s.inject("start-and-kill", fmt.Sprintf("%s after %s", node, after.Round(time.Millisecond)), true, func() error {
			return s.cluster.StartAndKill(node, after)
		}) {
			return false
		}
	}
	finished := s.finishedSoFar()
	if !s.inject("restart", node, true, func() error { return s.cluster.Restart(node) }) || !s.settleShards("restart "+node) {
		return false
	}
	return s.awaitCaughtUp(node, finished)
}

// A follower is killed and stays down for seconds while the other two keep
// accepting writes. After its restart it must hold everything the leader
// acknowledged in the meantime; the final state then compares every node.
func TestChaos_FollowerCatchUp(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for s.running() {
			leader := s.leader()
			if leader == "" {
				return
			}
			follower := s.pick(s.cluster.Others(leader))
			if !s.inject("kill", follower, true, func() error { return s.cluster.Kill(follower) }) || !s.settle("kill "+follower) {
				return
			}
			s.dwell(3*time.Second, 5*time.Second)
			finished := s.finishedSoFar()
			if !s.inject("restart", follower, true, func() error { return s.cluster.Restart(follower) }) || !s.settle("restart "+follower) {
				return
			}
			if !s.awaitCaughtUp(follower, finished) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

// Backups are taken while the leader is cut off, killed or shut down. Then every node
// is lost for good, and a new cluster goes on from the last backup with the same
// clients. It has to agree with everything that was acknowledged before the backup,
// and with everything it acknowledges itself.
func TestChaos_RestoreBackup(t *testing.T) {
	runScenario(t, func(s *scenario) {
		if !s.addBallast() {
			return
		}
		// A slow machine may take as long for the ballast as the faults are to last.
		s.deadline = time.Now().Add(*flagDuration)
		var last *backup
		for round := 0; last == nil || s.running(); round++ {
			if last = s.backupsDuringAFault(round); last == nil {
				return
			}
		}
		s.goOnFrom(last)
	})
}

// A node is cut off and removed while it cannot hear of it, comes back as it
// was, and is then replaced: it starts with an empty disk and is added while
// another link is cut. What was removed must disturb nobody, and what was
// added must hold everything once it is asked.
func TestChaos_ReplaceMember(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for round := 0; s.running(); round++ {
			leader := s.leader()
			if leader == "" {
				return
			}
			node := leader
			if round%2 == 1 {
				node = s.pick(s.cluster.Others(leader))
			}
			rest := s.cluster.Others(node)
			if !s.removeBehindItsBack(node, rest) || !s.replaceDuringACut(round, node, rest) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

// A node loses its disk at the worst moment: it is one of the two that have the
// last writes. The other one is down, and the third was cut off meanwhile. It
// starts with the settings of its first day. If it took part as the member that it
// was, the two would go on without those writes.
func TestChaos_LoseDisk(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for round := 0; s.running(); round++ {
			leader := s.leader()
			if leader == "" {
				return
			}
			other := s.pick(s.cluster.Others(leader))
			node, behind := leader, s.cluster.Others(leader, other)[0]
			if round%2 == 1 {
				node, other = other, node
			}
			if !s.loseDisk(node, other, behind) || !s.giveBack(node) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

// finishedSoFar returns the tasks whose result the server has acknowledged:
// tasks every node must end up holding as finished.
func (s *scenario) finishedSoFar() []string {
	seen := map[string]bool{}
	for _, op := range s.history.Ops() {
		if op.Kind == KindResult && op.Outcome == Ack {
			seen[op.TaskID] = true
		}
	}
	return sortedKeys(seen)
}

// awaitCaughtUp waits until a node that was down returns, from its own
// store, every given task as finished.
func (s *scenario) awaitCaughtUp(node string, finished []string) bool {
	started := time.Now()
	behind := finished
	for {
		var still []string
		for _, id := range behind {
			if t, found, err := s.api.GetTask(node, id); err != nil || !found || !terminal(t.Status) {
				still = append(still, id)
			}
		}
		if len(still) == 0 {
			s.t.Logf("%s holds all %d tasks finished before its restart, %s after it", node, len(finished), time.Since(started).Round(time.Millisecond))
			return true
		}
		if time.Since(started) > catchUpTimeout {
			s.problem("%s still lacks %d of %d finished tasks %s after its restart, for example %s",
				node, len(still), len(finished), catchUpTimeout, still[0])
			return false
		}
		behind = still
		time.Sleep(100 * time.Millisecond)
	}
}

// An attempt during which the machine has no local port to spare is void:
// whatever it observed is discarded, nothing is reported as a violation, and
// the scenario runs again.
func TestChaos_AttemptWithoutPortsIsVoid(t *testing.T) {
	attempts := 0
	runScenario(t, func(s *scenario) {
		attempts++
		if attempts == 1 {
			// What a client sees when the operating system refuses it a
			// port, and the kind of failure that follows from it.
			s.env.exhausted.Add(1)
			s.problem("simulated: no write was acknowledged because no connection could be opened")
		}
	})
	if attempts != 2 {
		t.Fatalf("the scenario ran %d times, want a void attempt and a fair one", attempts)
	}
}
