//go:build chaos && unix

package chaos

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A node that was away for long does not get the entries it lacks: the leader has
// written a snapshot since and cut its log behind it, so it sends the snapshot,
// and the node replaces the state of the shard with it. For that time its store
// holds nothing of the shard, or a part. The scenarios that restart a node within
// seconds never get there: a leader writes its first snapshot minutes after its
// start, and keeps thousands of entries behind it.

const (
	// trailingLogs is how many entries the nodes keep behind a snapshot here,
	// where the server keeps 2048: a node that is down when a snapshot is written
	// is behind it then, whatever it had before.
	trailingLogs = 128
	// snapshotRound is the shortest -chaos.duration with which a scenario waits
	// for snapshots. A node looks every two to four minutes whether its log has
	// grown by 8192 entries, and writes one when it has.
	snapshotRound = 5 * time.Minute
	// snapshotTimeout bounds the wait for the snapshots of the nodes that stay.
	// With three shards the workload needs about four minutes for 8192 entries of
	// each on a runner of CI, and the look after that comes up to four minutes
	// later. A machine that is three times slower needs twenty minutes.
	snapshotTimeout = 25 * time.Minute
	// loadTimeout bounds the wait for a snapshot of the leader once the node
	// runs: a leader that has not reached a node tries again after up to 10.24 s.
	loadTimeout = 15 * time.Second
	// holdLow and holdHigh bound how long a node is stopped during its start. A
	// leader asks a node that it did not reach again after 10.24 s and waits 10 s
	// for the answer, so after a little more than 10.24 s the request of nearly
	// every shard waits at the port of the node, and the snapshots come in as soon
	// as the node goes on with its start.
	holdLow, holdHigh = 10300 * time.Millisecond, 10800 * time.Millisecond
	// slowest is the most by which the links of a node are delayed while it
	// starts, so that a snapshot arrives at another moment of the start each time.
	slowest = 60 * time.Millisecond
	// answerTimeout is a little more than a leader waits for the answer of a node
	// to one request, which is ten seconds (transportTimeout in internal/raft).
	answerTimeout = 10500 * time.Millisecond
)

// short are the settings of a cluster whose nodes fall behind a snapshot.
var short = []string{"RAFT_TRAILING_LOGS=" + strconv.Itoa(trailingLogs)}

// loadStep is a line that a node writes while a snapshot of the leader comes in.
type loadStep struct {
	sign string
	// what the node does from the line on, and for how long at least.
	what   string
	within time.Duration
}

// loading are the steps of a snapshot that comes in, in their order.
var loading = []loadStep{
	{"raft: creating new snapshot", "receives a snapshot", 5 * time.Millisecond},
	{copied, "replaces the state of a shard", 20 * time.Millisecond},
	{installed, "has the snapshot of one shard", 50 * time.Millisecond},
}

const (
	// opened is the line that a Raft group of a node writes when it runs. From
	// the first of them on the port of the node takes the requests of the
	// leaders, while the groups that follow, and after them the repositories, are
	// yet to open.
	opened = "raft: entering follower state"
	// copied is the line of a node that has a snapshot of the leader on its disk
	// and begins to replace the state of the shard with it, and installed the one
	// that ends it.
	copied    = "raft: copied to local snapshot"
	installed = snapshotInstalled
	// restored is the line that names the last entry of a snapshot that a node
	// has loaded into its store.
	restored = "raft: snapshot restore progress"
	// groupsOpen and repositoriesOpen are the lines around the moment at which a
	// node reads the queues of every shard from its store.
	groupsOpen       = "raft replication enabled"
	repositoriesOpen = "pebble shards enabled"
)

// TestChaos_KillWhileASnapshotLoads leaves a node down until the two others have
// cut their logs behind snapshots that it has nothing of, and kills it two to
// five times while the snapshots come in. Then it has to become ready and to hold
// everything, in every shard. The cluster has three shards: their groups open one
// after the other, and the snapshot of the first can come while the others open.
//
// It would come seconds after the start if nothing was done about it, because the
// leaders ask a node that was away only every ten seconds. So the process is
// stopped for that long as soon as one, two or all of its groups run, as on a
// machine that has no CPU for it: the requests of the leaders wait at its port,
// and the snapshots arrive while it opens the rest.
//
// In the start that is left alone, what the node sends is stalled for ten seconds
// right after it has installed the first snapshot. The leader never gets the
// answer to the entries that it sent behind the snapshot, and sends them again to
// a node that has them.
func TestChaos_KillWhileASnapshotLoads(t *testing.T) {
	if *flagDuration < snapshotRound {
		t.Skipf("a node writes its first snapshot minutes after its start, so the scenario runs with -chaos.duration=%s or more (make test-chaos-long)", snapshotRound)
	}
	runPlan(t, plan{cluster: clusterSpec{shards: 3, env: short}, schedules: scheduleCommands, ordered: true, fanout: true, nemesis: func(s *scenario) {
		if !s.pauseUnderOneLeader() {
			return
		}
		for round := 0; round == 0 || s.running(); round++ {
			busiest, idle := s.busiest()
			if busiest == "" {
				return
			}
			// A node that leads nothing, and then the one that leads most: the
			// others elect leaders first, and it comes back as a follower.
			node := idle
			if round%2 == 1 {
				node = busiest
			}
			if !s.behindASnapshot(node) {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	}})
}

// behindASnapshot kills a node, waits until the others can only send it snapshots,
// starts it and kills it while they come in, and then lets it start and catch up.
func (s *scenario) behindASnapshot(node string) bool {
	rest := s.cluster.Others(node)
	from, err := logSize(s.cluster.nodes[node])
	if err != nil {
		s.problem("%v", err)
		return false
	}
	if !s.inject("kill", node, true, func() error { return s.cluster.Kill(node) }) || !s.settleShards("kill "+node) {
		return false
	}
	// Every shard has acknowledged a write since the kill, so what the others
	// call committed now is at least what the node has in its logs.
	last, err := s.cluster.committed(rest)
	if err != nil {
		s.problem("%v", err)
		return false
	}
	if !s.awaitCutBehind(rest, last) {
		return false
	}
	shards := len(last)
	// A leader that has the answer to its snapshot sends no other. So that the
	// start that is left alone still has a snapshot to get, the node is killed
	// after a snapshot is installed at most once, and then with one group open,
	// whose snapshot is the only one that the node has got by then as a rule.
	// The last kill comes while a snapshot is received.
	afterInstall := false
	for kills := 2 + s.rng.IntN(4); kills > 0; kills-- {
		step, groups := loading[s.rng.IntN(len(loading))], 1+s.rng.IntN(shards)
		switch {
		case kills == 1:
			step = loading[0]
		case step.sign == installed && afterInstall:
			step = loading[s.rng.IntN(len(loading)-1)]
		case step.sign == installed:
			afterInstall, groups = true, 1
		}
		if !s.startAndKillWhileItLoads(node, groups, step) {
			return false
		}
	}
	finished := s.finishedSoFar()
	if !s.startBehind(node, shards) || !s.settleShards("start "+node) {
		return false
	}
	if !s.awaitCaughtUp(node, finished) {
		return false
	}
	got, err := received(s.cluster.nodes[node], from)
	if err != nil {
		s.problem("%v", err)
		return false
	}
	if len(got) < shards {
		s.problem("%s got a snapshot of %d of %d shards %v and the entries of the others, although no node had them any more: the scenario did not get its fault",
			node, len(got), shards, sortedKeys(got))
		return false
	}
	return true
}

// startAndKillWhileItLoads starts a node, holds it with the given number of its
// groups open while the leaders ask, and kills it at a step of a snapshot that
// comes in. A leader sends its snapshot again until it has the answer to it, so
// one comes in most starts. When none does within loadTimeout the node is killed
// all the same.
func (s *scenario) startAndKillWhileItLoads(node string, groups int, step loadStep) bool {
	moment, hold, slow := between(s.rng, 0, step.within), between(s.rng, holdLow, holdHigh), between(s.rng, 0, slowest)
	target := fmt.Sprintf("%s %s after it %s, held for %s with %d of its groups open, links slower by %s",
		node, moment.Round(100*time.Microsecond), step.what, hold.Round(100*time.Millisecond), groups, slow.Round(time.Millisecond))
	return s.inject("start-and-kill", target, true, func() error {
		s.cluster.slowDown(node, slow)
		defer s.cluster.Heal()
		start, err := s.cluster.StartHeld(node, groups, hold)
		if err != nil {
			return err
		}
		seen, err := s.cluster.KillAt(node, start, step.sign, moment, loadTimeout)
		if err == nil && !seen {
			s.t.Logf("%s did not write %q within %s and was killed then", node, step.sign, loadTimeout)
		}
		s.noteLoadedWhileOpening(node, start)
		return err
	})
}

// startBehind starts a node for good. It is held as in the starts before, so that
// a snapshot arrives while it starts, and its answer to the first entries behind
// the snapshot is lost. It has to become ready all the same.
func (s *scenario) startBehind(node string, shards int) bool {
	// Slower by ten milliseconds at least: the cut has to fall between two
	// answers of the node that are two delays apart.
	hold, slow, groups := between(s.rng, holdLow, holdHigh), between(s.rng, 10*time.Millisecond, slowest), 1+s.rng.IntN(shards)
	target := fmt.Sprintf("%s, held for %s with %d of its groups open, links slower by %s, its answers held back for %s after the first snapshot",
		node, hold.Round(100*time.Millisecond), groups, slow.Round(time.Millisecond), answerTimeout)
	return s.inject("start", target, true, func() error {
		s.cluster.slowDown(node, slow)
		defer s.cluster.Heal()
		start, err := s.cluster.StartHeld(node, groups, hold)
		if err != nil {
			return err
		}
		if err := s.loseTheFirstAnswer(node, start, s.cluster.delay+slow); err != nil {
			return err
		}
		err = s.cluster.waitReady(node, startTimeout)
		s.noteLoadedWhileOpening(node, start)
		return err
	})
}

// noteLoadedWhileOpening logs the shards whose snapshot a node was loading while
// it read the queues from its store, in the start that began when its log had the
// given size. That is the moment the holding aims at, and it does not always hit.
func (s *scenario) noteLoadedWhileOpening(node string, start int64) {
	written, err := logSince(s.cluster.nodes[node], start)
	if err != nil {
		return
	}
	loads, during, opening := map[string]bool{}, map[string]bool{}, false
	for line := range strings.Lines(written) {
		switch {
		case strings.Contains(line, copied):
			loads[shardOf(line)] = true
			if opening {
				during[shardOf(line)] = true
			}
		case strings.Contains(line, installed):
			delete(loads, shardOf(line))
		case strings.Contains(line, groupsOpen):
			opening = true
			for shard := range loads {
				during[shard] = true
			}
		case strings.Contains(line, repositoriesOpen):
			opening = false
		}
	}
	if len(during) > 0 {
		s.t.Logf("%s was loading the snapshot of shard %s while it opened its repositories", node, strings.Join(sortedKeys(during), " and "))
	}
}

// loseTheFirstAnswer stalls what a node sends to the others, from the moment it
// has installed a snapshot until the leader has given up waiting. The leader has
// the answer to the snapshot by then and sends the entries behind it. The node
// takes them, and its answer to that never arrives: the leader sends them again,
// to a node whose log ends behind the snapshot now and no longer at it.
//
// The same happens to a node whose disk takes ten seconds for those entries, and
// to one whose connection breaks in that moment. latency is the delay of the
// links of the node, each way.
func (s *scenario) loseTheFirstAnswer(node string, start int64, latency time.Duration) error {
	seen, err := s.cluster.awaitLine(node, start, installed, loadTimeout)
	if err != nil {
		return err
	}
	if !seen {
		s.t.Logf("%s installed no snapshot within %s, so none of its answers was held back: the leaders had the answers to their snapshots before", node, loadTimeout)
		return nil
	}
	// The answer to the snapshot is on its way for one delay, and the answer to
	// the entries cannot leave before two more have passed.
	time.Sleep(2 * latency)
	for _, other := range s.cluster.Others(node) {
		s.cluster.PartitionOneWay(node, other)
	}
	time.Sleep(answerTimeout)
	taken, err := s.entriesBehindSnapshots(node, start)
	s.cluster.Heal()
	if err != nil {
		return err
	}
	if len(taken) == 0 {
		s.t.Logf("%s had taken no entry behind the snapshots it installed in this start when its answers were let through again", node)
		return nil
	}
	s.t.Logf("while the answers of %s were held back for %s it took entries behind the snapshot it had just installed: %s",
		node, answerTimeout, strings.Join(taken, ", "))
	return nil
}

// entriesBehindSnapshots returns, for each shard of which a node has installed a
// snapshot since its log had the size start, how many entries behind the snapshot
// its store holds now, where it holds any.
func (s *scenario) entriesBehindSnapshots(node string, start int64) ([]string, error) {
	written, err := logSince(s.cluster.nodes[node], start)
	if err != nil {
		return nil, err
	}
	ends, done := map[string]uint64{}, map[string]bool{}
	for line := range strings.Lines(written) {
		switch {
		case strings.Contains(line, restored):
			_, rest, _ := strings.Cut(line, `"last-index":`)
			number, _, _ := strings.Cut(rest, ",")
			if end, err := strconv.ParseUint(strings.TrimSpace(number), 10, 64); err == nil {
				ends[shardOf(line)] = end
			}
		case strings.Contains(line, installed):
			done[shardOf(line)] = true
		}
	}
	groups, err := s.cluster.groups(node)
	if err != nil {
		return nil, err
	}
	var taken []string
	for shard, g := range groups {
		name := strconv.Itoa(shard)
		if end, ok := ends[name]; ok && done[name] && g.applied > end {
			taken = append(taken, fmt.Sprintf("%d of shard %d", g.applied-end, shard))
		}
	}
	return taken, nil
}

// awaitCutBehind waits until each of the nodes has, for every shard, cut its log
// behind a snapshot that ends at least twice trailingLogs after the given entry.
// Such a node keeps nothing of what follows the entry, so whichever of them leads
// has to send the snapshot to a node that ends there.
//
// The metrics give the entries a node has applied and the age of its newest
// snapshot. A snapshot that was begun after the node had applied an entry holds it.
func (s *scenario) awaitCutBehind(nodes []string, last []uint64) bool {
	type progress struct {
		// applied is when the node was seen to have applied enough, and cut when
		// a snapshot begun after that was seen first.
		applied, cut time.Time
	}
	states := map[string][]progress{}
	for _, id := range nodes {
		states[id] = make([]progress, len(last))
	}
	for started := time.Now(); ; time.Sleep(time.Second) {
		open, example := 0, ""
		for _, id := range nodes {
			asked := time.Now()
			groups, err := s.cluster.groups(id)
			if err == nil && len(groups) != len(last) {
				err = fmt.Errorf("%s has %d shards in its metrics, not %d", id, len(groups), len(last))
			}
			if err != nil {
				open, example = open+len(last), err.Error()
				continue
			}
			for shard, g := range groups {
				p := &states[id][shard]
				if p.applied.IsZero() && g.applied >= last[shard]+2*trailingLogs {
					p.applied = time.Now()
				}
				// The age is of a moment after the question, so the snapshot is
				// no older than this.
				if begun := asked.Add(-g.snapshotAge); p.cut.IsZero() && !p.applied.IsZero() && g.snapshot && begun.After(p.applied.Add(time.Second)) {
					p.cut = time.Now()
				}
				// The log is cut right after the snapshot is written.
				if p.cut.IsZero() || time.Since(p.cut) < time.Second {
					open++
					example = fmt.Sprintf("%s has applied entry %d of shard %d and waits for a snapshot after entry %d", id, g.applied, shard, last[shard]+2*trailingLogs)
				}
			}
		}
		if open == 0 {
			s.t.Logf("%s have cut their logs behind snapshots that end at least %d entries after the last one the node that is down can have, %s after its kill",
				strings.Join(nodes, " and "), 2*trailingLogs, time.Since(started).Round(time.Second))
			return true
		}
		if err := s.cluster.Crashed(); err != nil {
			s.problem("%v", err)
			return false
		}
		if time.Since(started) > snapshotTimeout {
			s.problem(unfair+"%d of %d logs were not cut behind a new snapshot within %s, for example: %s. The scenario did not get its fault",
				open, len(nodes)*len(last), snapshotTimeout, example)
			return false
		}
	}
}

// group is what the metrics of a node say of the Raft group of one shard.
type group struct {
	committed, applied uint64
	// snapshot says that the node has a snapshot, and snapshotAge how long ago
	// the newest one was begun.
	snapshot    bool
	snapshotAge time.Duration
}

// groups reads the Raft groups of a node from its metrics, by shard.
func (c *Cluster) groups(id string) ([]group, error) {
	status, body, err := c.get(id, "/metrics", "", 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("the metrics of %s: %w", id, err)
	}
	var groups []group
	for line := range strings.Lines(string(body)) {
		name, rest, found := strings.Cut(strings.TrimSpace(line), `{shard="`)
		if !found || !strings.HasPrefix(name, "codeq_raft_") {
			continue
		}
		label, number, found := strings.Cut(rest, `"} `)
		shard, err := strconv.Atoi(label)
		if !found || err != nil || shard < 0 || shard > 1023 {
			continue
		}
		value, err := strconv.ParseFloat(number, 64)
		if err != nil {
			return nil, fmt.Errorf("the metrics of %s: %q: %w", id, line, err)
		}
		for len(groups) <= shard {
			groups = append(groups, group{})
		}
		g := &groups[shard]
		switch name {
		case "codeq_raft_commit_index":
			g.committed = uint64(value)
		case "codeq_raft_applied_index":
			g.applied = uint64(value)
		case "codeq_raft_last_snapshot_age_seconds":
			g.snapshot, g.snapshotAge = true, time.Duration(value*float64(time.Second))
		}
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("the metrics of %s name no Raft group: status %d", id, status)
	}
	return groups, nil
}

// committed returns, for every shard, the last entry that one of the nodes
// calls committed.
func (c *Cluster) committed(nodes []string) ([]uint64, error) {
	var last []uint64
	for _, id := range nodes {
		groups, err := c.groups(id)
		if err != nil {
			return nil, err
		}
		for shard, g := range groups {
			for len(last) <= shard {
				last = append(last, 0)
			}
			last[shard] = max(last[shard], g.committed)
		}
	}
	return last, nil
}

// slowDown delays what a node and the others send each other by more than the
// links are delayed anyway. Heal ends it.
func (c *Cluster) slowDown(id string, by time.Duration) {
	for _, other := range c.Others(id) {
		c.Latency(id, other, c.delay+by)
		c.Latency(other, id, c.delay+by)
	}
}

// StartHeld starts a node that is down, stops its process as soon as the given
// number of its Raft groups run, and lets it go on after the given time. What
// reaches its port meanwhile waits there. It returns the size of the log of the
// node before the start.
func (c *Cluster) StartHeld(id string, groups int, hold time.Duration) (int64, error) {
	n := c.nodes[id]
	n.mark("start, to be stopped for %s when %d of its Raft groups run", hold, groups)
	from, err := logSize(n)
	if err != nil {
		return 0, err
	}
	if err := n.start(); err != nil {
		return from, err
	}
	seen, err := c.awaitLines(id, from, opened, groups, startTimeout)
	if err != nil {
		return from, err
	}
	if !seen {
		return from, fmt.Errorf("%s had not opened %d Raft groups within %s of its start\n%s", id, groups, startTimeout, c.LogTail(id, 40))
	}
	if err := c.Pause(id); err != nil {
		return from, err
	}
	time.Sleep(hold)
	return from, c.Resume(id)
}

// KillAt kills a node a moment after its log shows the sign, in what it wrote
// since the log had the size from, or after the bound when it does not. It
// reports whether the sign came.
func (c *Cluster) KillAt(id string, from int64, sign string, moment, bound time.Duration) (bool, error) {
	seen, err := c.awaitLine(id, from, sign, bound)
	if err != nil {
		return false, err
	}
	if seen {
		time.Sleep(moment)
	}
	if err := c.nodes[id].crashed(); err != nil {
		return seen, fmt.Errorf("%w\n%s", err, c.LogTail(id, 40))
	}
	return seen, c.Kill(id)
}

// awaitLine waits until a node has written the text since its log had the size
// from, and reports whether it did within the bound. A process that ends by
// itself meanwhile is an error.
func (c *Cluster) awaitLine(id string, from int64, text string, bound time.Duration) (bool, error) {
	return c.awaitLines(id, from, text, 1, bound)
}

// awaitLines is awaitLine for a text that the node has to write several times.
func (c *Cluster) awaitLines(id string, from int64, text string, times int, bound time.Duration) (bool, error) {
	n := c.nodes[id]
	for deadline := time.Now().Add(bound); ; time.Sleep(time.Millisecond) {
		written, err := logSince(n, from)
		if err != nil {
			return false, err
		}
		if strings.Count(written, text) >= times {
			return true, nil
		}
		if err := n.crashed(); err != nil {
			return false, fmt.Errorf("%w\n%s", err, c.LogTail(id, 40))
		}
		if time.Now().After(deadline) {
			return false, nil
		}
	}
}

// received returns the shards of which a node has put a snapshot of the leader
// on its disk since its log had the given size.
func received(n *node, from int64) (map[string]bool, error) {
	written, err := logSince(n, from)
	if err != nil {
		return nil, err
	}
	shards := map[string]bool{}
	for line := range strings.Lines(written) {
		if strings.Contains(line, copied) {
			shards[shardOf(line)] = true
		}
	}
	if shards[""] {
		return nil, fmt.Errorf("%s logged a snapshot without its shard", n.id)
	}
	return shards, nil
}

// shardOf returns the shard that a line of the log of a node is about, and ""
// when it names none.
func shardOf(line string) string {
	_, rest, found := strings.Cut(line, `"shard":`)
	if !found {
		return ""
	}
	shard, _, _ := strings.Cut(rest, ",")
	return strings.Trim(shard, "} \n")
}

// logSize returns how long the log of a node is now.
func logSize(n *node) (int64, error) {
	info, err := os.Stat(filepath.Join(n.dir, "node.log"))
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// logSince returns what a node has logged since its log had the given size.
func logSince(n *node, from int64) (string, error) {
	f, err := os.Open(filepath.Join(n.dir, "node.log"))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return "", err
	}
	written, err := io.ReadAll(f)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return string(written), nil
}
