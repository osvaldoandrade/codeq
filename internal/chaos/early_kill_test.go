//go:build chaos && unix

package chaos

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A start that dies in its first milliseconds has opened the store and done
// little else. The store has the mark of that start then, and the record of the
// last entry that the state holds still has the mark of the start before it.
// Before #992 the next start took that for a store that somebody had opened
// without Raft: it dropped the record and built the state again from its log, and
// while it did so the node answered reads from what it had rebuilt so far. A
// schedule was as it had been seconds before, and a task that the node had
// returned already did not exist.

const (
	// storeOpen is in the first line that a node writes once its store is open.
	// From there to the line of its Raft group, where the record is written anew,
	// a start has what the scenario is after: 20 ms on a runner of CI, where the
	// store is open 16 ms after the start, and more on a slower machine, where it
	// can take ten times as long to open.
	storeOpen = `"msg":"cluster version"`
	// latestKill is the longest that a start of a round lives after that line,
	// and killStep by how much the next one lives longer than the one before.
	latestKill, killStep = 20 * time.Millisecond, 2 * time.Millisecond
	// openTimeout bounds the wait for the line.
	openTimeout = 10 * time.Second
	// slowStart is by how much the links of the node are slower while it starts
	// for good. What the leader has committed reaches the node that much later,
	// and a node that builds its state again has an old one for that long.
	slowStart = 200 * time.Millisecond
	// heldTasks is how many tasks a round asks the node for, before its kill and
	// after its start.
	heldTasks = 16
	// replayed is in the line of a node that builds its state again from its log.
	replayed = `"codeq_raft_replay"`
)

// TestChaos_KillInTheFirstMilliseconds kills a node, starts it eleven times and
// kills it each time within 20 ms of the moment its store is open, and then lets
// it start, on links that are slower by 200 ms. From its first answer on it asks
// the node for the schedules and for tasks that the node had returned before the
// kill. The node may refuse to answer while it is not ready. What it does answer
// must not be older than what it answered before: no schedule after an earlier
// slot (I8), and none and no task missing.
//
// The kills are counted from a line of the node and not from its start, because
// a machine decides how long a store takes to open: 16 ms on a runner of CI, and
// 280 ms on a laptop that is busy.
func TestChaos_KillInTheFirstMilliseconds(t *testing.T) {
	runScenario(t, func(s *scenario) {
		for round := 0; s.running(); round++ {
			leader := s.leader()
			if leader == "" {
				return
			}
			node := s.pick(s.cluster.Others(leader))
			if round%2 == 1 {
				node = leader
			}
			if !s.killInItsFirstMilliseconds(node) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	})
}

// killInItsFirstMilliseconds is one round of the scenario with one node.
func (s *scenario) killInItsFirstMilliseconds(node string) bool {
	n := s.cluster.nodes[node]
	held := s.heldBy(node, heldTasks)
	// What the node says of the schedules right before it goes: the checker
	// compares every later answer of the node with it.
	var known []string
	for _, command := range scheduleCommands {
		if s.api.ReadSchedule(node, command).Outcome == Ack {
			known = append(known, command)
		}
	}
	from, err := logSize(n)
	if err != nil {
		s.problem("%v", err)
		return false
	}
	if !s.inject("kill", node, true, func() error { return s.cluster.Kill(node) }) || !s.settle("kill "+node) {
		return false
	}
	starts, opened := int(latestKill/killStep)+1, 0
	if !s.inject("start-and-kill", fmt.Sprintf("%s %d times, up to %s after its store is open", node, starts, latestKill), true, func() error {
		for after := time.Duration(0); after <= latestKill; after += killStep {
			seen, err := s.cluster.StartAndKillAt(node, storeOpen, after, openTimeout)
			if err != nil {
				return err
			}
			if seen {
				opened++
			}
		}
		if opened == 0 {
			return fmt.Errorf("%s did not write %s in any of %d starts: the scenario does not know any more when a store is open", node, storeOpen, starts)
		}
		return nil
	}) {
		return false
	}
	finished := s.finishedSoFar()
	if !s.inject("start", fmt.Sprintf("%s, links slower by %s", node, slowStart), true, func() error {
		s.cluster.slowDown(node, slowStart)
		defer s.cluster.Heal()
		n.mark("start")
		if err := n.start(); err != nil {
			return err
		}
		return s.readUntilReady(node, known, held)
	}) || !s.settle("start "+node) {
		return false
	}
	if written, err := logSince(n, from); err == nil {
		s.t.Logf("%s built its state again from its log in %d of the %d starts", node, strings.Count(written, replayed), starts+1)
	}
	return s.awaitCaughtUp(node, finished)
}

// StartAndKillAt starts a node that is down and kills it a moment after its log
// shows the sign, or after the bound when it does not. It reports whether the
// sign came.
func (c *Cluster) StartAndKillAt(id, sign string, moment, bound time.Duration) (bool, error) {
	n := c.nodes[id]
	n.mark("start, to be killed %s after its store is open", moment)
	from, err := logSize(n)
	if err != nil {
		return false, err
	}
	if err := n.start(); err != nil {
		return false, err
	}
	return c.KillAt(id, from, sign, moment, bound)
}

// heldBy returns up to n tasks that a node returns from its own store now, the
// newest of those whose create was acknowledged.
func (s *scenario) heldBy(node string, n int) []string {
	var held []string
	seen := map[string]bool{}
	ops := s.history.Ops()
	for i := len(ops) - 1; i >= 0 && len(held) < n && len(seen) < 4*n; i-- {
		op := ops[i]
		if op.Kind != KindCreate || op.Outcome != Ack || op.Task == nil || seen[op.Task.ID] {
			continue
		}
		seen[op.Task.ID] = true
		if _, found, err := s.api.GetTask(node, op.Task.ID); err == nil && found {
			held = append(held, op.Task.ID)
		}
	}
	return held
}

// readUntilReady asks a node that starts for the given schedules and tasks, which
// it had returned before it was killed, one request after the other until it is
// ready. A node that is not ready may refuse, and one that does not listen yet
// cannot answer. An answer that there is no such schedule or task is a store that
// went back in time, as a schedule after an earlier slot is, which the checker
// finds in the history (I8).
func (s *scenario) readUntilReady(node string, schedules, tasks []string) error {
	answered, refused, missing := 0, 0, 0
	gone := func(what, name string) {
		if missing++; missing == 1 {
			s.problem("I8 store-went-back: %s answered at %s that there is no %s %s, which it had returned before it was killed: it reads from a store that it is building again",
				node, stamp(time.Now()), what, name)
		}
	}
	for started, i := time.Now(), 0; ; i++ {
		for _, command := range schedules {
			switch op := s.api.ReadSchedule(node, command); {
			case op.Outcome == Ack:
				answered++
			case op.Status == http.StatusNotFound:
				gone("schedule of", command)
			case op.Status != 0:
				refused++
			}
		}
		if len(tasks) > 0 {
			id := tasks[i%len(tasks)]
			switch _, found, err := s.api.GetTask(node, id); {
			case err != nil:
				refused++
			case found:
				answered++
			default:
				gone("task", id)
			}
		}
		if status, _, err := s.cluster.get(node, "/readyz", "", time.Second); err == nil && status == http.StatusOK {
			s.t.Logf("before it was ready, %s after its start, %s answered %d reads of schedules and tasks, refused %d, and said %d times that something it had returned before did not exist",
				time.Since(started).Round(time.Millisecond), node, answered, refused, missing)
			return nil
		}
		if err := s.cluster.nodes[node].crashed(); err != nil {
			return fmt.Errorf("%w\n%s", err, s.cluster.LogTail(node, 40))
		}
		if time.Since(started) > startTimeout {
			return fmt.Errorf("%s was not ready within %s of its start\n%s", node, startTimeout, s.cluster.LogTail(node, 40))
		}
	}
}
