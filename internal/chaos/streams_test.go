//go:build chaos && unix

package chaos

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// In these scenarios workers and producers use the gRPC streams, with the clients
// that users have, next to the clients of the HTTP API that every scenario has. The
// checker judges both by the same rules. What is new is that a client has to find its
// way back by itself after every fault.

// runStreams runs a scenario whose every round is one fault and the way back from it.
func runStreams(t *testing.T, round func(s *scenario, clients *streamClients, n int) bool) {
	t.Helper()
	runPlan(t, plan{cluster: clusterSpec{streams: true}, nemesis: func(s *scenario) {
		clients, ok := s.startStreams()
		for n := 0; ok && s.running(); n++ {
			ok = round(s, clients, n)
		}
		clients.finish()
	}})
}

// The leader is killed with SIGKILL, and with it the connection of every client. The
// answers to the last messages are lost with it: a worker that has reported a result
// does not know whether the next leader has it, and a producer whether its task exists.
func TestChaos_StreamsKillLeader(t *testing.T) {
	runStreams(t, func(s *scenario, clients *streamClients, _ int) bool {
		leader := s.leader()
		if leader == "" || !s.inject("kill", leader, true, func() error { return s.cluster.Kill(leader) }) || !clients.settle("kill "+leader) {
			return false
		}
		s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		if !s.inject("restart", leader, true, func() error { return s.cluster.Restart(leader) }) || !clients.settle("restart "+leader) {
			return false
		}
		s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		return true
	})
}

// A node is shut down with SIGTERM and started again, as a rolling restart does: the
// leader in every other round, which has to send its clients to the next one and to
// take what they still have to report, and a follower in the others.
func TestChaos_StreamsStop(t *testing.T) {
	runStreams(t, func(s *scenario, clients *streamClients, n int) bool {
		leader := s.leader()
		if leader == "" {
			return false
		}
		node := leader
		if n%2 == 1 {
			node = s.pick(s.cluster.Others(leader))
		}
		if !s.inject("stop", node, true, func() error { return s.cluster.Stop(node) }) || !clients.settle("stop "+node) {
			return false
		}
		if !s.inject("start", node, true, func() error { return s.cluster.Restart(node) }) || !clients.settle("start "+node) {
			return false
		}
		s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		return true
	})
}

// The leader is cut off from both followers and not from its clients. Their
// connections are in order, and the node at the other end has nothing to say any more:
// it has to tell them so, and must not take a result or a task that it cannot commit.
func TestChaos_StreamsPartitionLeader(t *testing.T) {
	runStreams(t, func(s *scenario, clients *streamClients, _ int) bool {
		leader := s.leader()
		if leader == "" {
			return false
		}
		majority := s.cluster.Others(leader)
		target := leader + " | " + strings.Join(majority, ",")
		if !s.inject("partition", target, true, func() error {
			s.cluster.Partition([]string{leader}, majority)
			_, err := s.cluster.WaitLeaderAmong(majority, *flagRecovery)
			return err
		}) || !clients.settle("partition "+target) {
			return false
		}
		s.dwell(time.Second, 2500*time.Millisecond)
		if !s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) || !clients.settle("heal") {
			return false
		}
		s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		return true
	})
}

// Every node goes at the same time, and all of them come back with what is on their
// disks: killed in two rounds, and stopped in the third, which takes longer.
// No node remembers anything then: not who was connected, nor which tasks it had handed
// out. The workers still run theirs. The nodes are left alone for a few seconds after
// that, because a leader looks for leases that are over every 2 seconds, and only then
// shows that it has forgotten one that is not.
func TestChaos_StreamsRestartAll(t *testing.T) {
	runStreams(t, func(s *scenario, clients *streamClients, n int) bool {
		all, name, end := strings.Join(s.cluster.ids, ","), "kill", s.cluster.Kill
		if n%3 == 2 {
			name, end = "stop", s.cluster.Stop
		}
		if !s.inject(name, all, false, func() error { return s.onEveryNode(end) }) {
			return false
		}
		s.dwell(200*time.Millisecond, time.Second)
		if !s.inject("start", all, true, func() error { return s.onEveryNode(s.cluster.Restart) }) || !clients.settle(fmt.Sprintf("%s and start %s", name, all)) {
			return false
		}
		s.dwell(3*time.Second, 4*time.Second)
		return true
	})
}

// onEveryNode does something with all nodes at the same time.
func (s *scenario) onEveryNode(do func(id string) error) error {
	errs := make([]error, len(s.cluster.ids))
	var wg sync.WaitGroup
	for i, id := range s.cluster.ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = do(id)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}
