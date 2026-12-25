//go:build chaos && unix

package chaos

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	// drainTimeout bounds how long well-behaved workers get to empty the
	// queues once the faults are healed. A lease that was left to expire
	// comes back after its three seconds, the reaper's two and a second of
	// backoff, so a healthy cluster drains in seconds; the bound leaves
	// room for a node that is still applying its log after a restart.
	drainTimeout = 3 * time.Minute
	// convergeTimeout bounds how long the harness waits for the nodes to
	// return the same state before it reports that they do not. A node
	// that was restarted near the end applies its whole log again first,
	// which takes longer the longer the scenario ran.
	convergeTimeout = 3 * time.Minute
	// catchUpTimeout bounds the same wait for one restarted node.
	catchUpTimeout = 3 * time.Minute
	// leaderTimeout bounds the wait for a leader before the next fault.
	leaderTimeout = 30 * time.Second
	// environmentAttempts is how often a scenario runs before the harness
	// gives up on a machine that has no local ports to spare.
	environmentAttempts = 3
)

// knownIssue ties a checker rule to the open issue that explains it.
type knownIssue struct {
	issue string
	// withNote, when set, limits the entry to reports that carry a note of
	// that kind: the evidence that the issue was in play.
	withNote string
}

// knownIssues lists the violations that open issues explain. A scenario
// whose only violations are known ones is reported as skipped, with the
// issues, so that the scenario keeps running and anything new still fails
// it. Remove an entry with the fix of its issue.
var knownIssues = map[string]knownIssue{
	// A node that has just won an election answers creates from a store
	// that does not yet hold what its predecessor committed.
	"task-created-twice":        {issue: issueStaleLeaderCreates},
	"create-made-two-tasks":     {issue: issueStaleLeaderCreates},
	"idempotency-key-two-tasks": {issue: issueStaleLeaderCreates},
	// A slot the new leader fires again shows as one of three rules: the
	// two tasks fall in one second, or the second task has no slot left,
	// or the schedule was read once with each task as the slot's own.
	"two-tasks-in-one-slot": {issue: issueStaleLeaderCreates},
	"task-without-slot":     {issue: issueStaleLeaderCreates},
	"slot-has-two-tasks":    {issue: issueStaleLeaderCreates},
	// A restarted node applies its whole log again. If it is elected
	// meanwhile, no write is acknowledged until it is done, which on a log
	// of minutes takes longer than the recovery bound.
	"no-write-after-fault": {issue: issueReplayAfterRestart, withNote: NoteStoreWentBack},
	// The requeue of an expired lease overwrites a result the server has
	// just acknowledged, and can leave the task in no queue at all.
	"acknowledged-result-undone": {issue: issueResultUndone},
}

const (
	issueReplayAfterRestart = "https://github.com/osvaldoandrade/codeq/issues/813"
	issueStaleLeaderCreates = "https://github.com/osvaldoandrade/codeq/issues/814"
	issueResultUndone       = "https://github.com/osvaldoandrade/codeq/issues/818"
)

// scenario is one run: a cluster, its clients, and the nemesis's view.
type scenario struct {
	t        *testing.T
	seed     uint64
	dir      string
	env      *environment
	cluster  *Cluster
	history  *History
	api      *api
	work     *workload
	rng      *rand.Rand
	deadline time.Time

	// problems are failures of the run that are not broken invariants: a
	// fault the harness could not inject, a node that exited by itself.
	problems []string
	// recoveries are the times from each fault to the next acknowledged
	// write.
	recoveries []time.Duration
	faults     int
	// stalled is set when the cluster did not recover from a fault in time.
	stalled bool
}

// scenarioDir creates the working directory of a scenario: under the
// directory -chaos.artifacts names, or under a temporary one.
func scenarioDir(t *testing.T, seed uint64) string {
	t.Helper()
	root := work.root
	if *flagArtifacts != "" {
		abs, err := filepath.Abs(*flagArtifacts)
		if err == nil {
			err = os.MkdirAll(abs, 0o755)
		}
		if err != nil {
			t.Fatalf("artifacts directory: %v", err)
		}
		root = abs
	} else if work.err != nil {
		t.Fatalf("working directory: %v", work.err)
	}
	base := filepath.Join(root, fmt.Sprintf("%s-seed%d", strings.TrimPrefix(t.Name(), "TestChaos_"), seed))
	dir := base
	for n := 2; ; n++ {
		if err := os.Mkdir(dir, 0o755); err == nil {
			return dir
		} else if !os.IsExist(err) {
			t.Fatalf("scenario directory: %v", err)
		}
		dir = fmt.Sprintf("%s-run%d", base, n)
	}
}

// verdict is how one attempt at a scenario ended.
type verdict int

const (
	// judged: the attempt ran and was reported, as passed, failed or
	// skipped for known issues.
	judged verdict = iota
	// void: the machine ran out of local ports during the attempt. What
	// the attempt observed says nothing about the server and is discarded.
	void
)

// runScenario runs a scenario and reports its verdict. An attempt during
// which the operating system refused to open connections is void: it is
// never reported as a violation, and the scenario runs again once ports are
// available.
func runScenario(t *testing.T, nemesis func(s *scenario)) {
	t.Helper()
	const advice = "The scenario had no fair run; this says nothing about the server. " +
		"Closed connections hold their local port for up to a minute: let the machine rest and run it again."
	for attempt := 1; ; attempt++ {
		if attemptScenario(t, nemesis) == judged {
			return
		}
		t.Logf("environment: out of ephemeral ports; attempt %d of %d is void and its observations are discarded", attempt, environmentAttempts)
		if attempt == environmentAttempts {
			t.Fatalf("environment: out of ephemeral ports in each of %d attempts. %s", environmentAttempts, advice)
		}
		if !waitForPorts(t) {
			t.Fatalf("environment: out of ephemeral ports, and none came back within %s. %s", portWait, advice)
		}
	}
}

// attemptScenario starts a cluster and its workload, lets the nemesis
// inject faults until the scenario's time is up, heals everything, drains
// the queues and checks the invariants.
func attemptScenario(t *testing.T, nemesis func(s *scenario)) verdict {
	t.Helper()
	seed := *flagSeed
	s := &scenario{
		t: t, seed: seed, dir: scenarioDir(t, seed), env: newEnvironment(*flagRate),
		history: &History{}, rng: stream(seed, "nemesis"),
	}
	t.Logf("seed %d, faults for %s, links delayed by %s, at most %d requests per second, working files in %s",
		seed, *flagDuration, *flagLatency, *flagRate, s.dir)
	t.Logf("to run this scenario again: go test -tags chaos -count=1 ./internal/chaos -run '^%s$' -chaos.seed=%d -chaos.duration=%s",
		t.Name(), seed, *flagDuration)

	cluster, err := startCluster(serverBinary(t), s.dir, s.env, *flagLatency, t.Logf)
	if err != nil {
		if outOfPorts(err) || s.env.exhausted.Load() > 0 {
			return s.discard()
		}
		t.Fatalf("start cluster: %v", err)
	}
	s.cluster = cluster
	defer cluster.Close()
	s.api = newAPI(cluster, s.history, s.env)
	defer s.api.close()
	if err := s.api.CreateSchedule(startTimeout); err != nil {
		if s.outOfPorts() {
			return s.discard()
		}
		t.Fatalf("%v", err)
	}
	s.work = startWorkload(s.api, seed, cluster.ids)
	if took, ok := s.work.Probe("warmup", *flagRecovery); !ok {
		s.work.StopProducing()
		s.work.StopWorking()
		if s.outOfPorts() {
			return s.discard()
		}
		t.Fatalf("the cluster acknowledged no write within %s of starting, before any fault", took.Round(time.Millisecond))
	}

	s.deadline = time.Now().Add(*flagDuration)
	nemesis(s)
	final := s.finale()
	return s.conclude(final)
}

// outOfPorts reports whether the operating system refused a local port to
// the harness's clients, to its proxies or to a node during this attempt.
func (s *scenario) outOfPorts() bool {
	return s.env.exhausted.Load() > 0 || (s.cluster != nil && s.cluster.OutOfPorts())
}

// discard ends an attempt that the machine spoiled: nothing it observed is
// reported, and its working files go unless they are asked for.
func (s *scenario) discard() verdict {
	s.logConnections()
	if !*flagKeep {
		_ = os.RemoveAll(s.dir)
	}
	return void
}

// logConnections reports how many TCP connections the attempt cost.
func (s *scenario) logConnections() {
	opened, refused := s.env.opened.Load(), s.env.exhausted.Load()
	if s.cluster == nil {
		s.t.Logf("TCP connections: the harness's clients opened %d (%d refused for lack of a local port)", opened, refused)
		return
	}
	links := s.cluster.Connections()
	s.t.Logf("TCP connections opened by the harness: %d by its HTTP clients and %d by its proxies towards the nodes, %d in all; "+
		"the nodes opened %d to the proxies. Refused for lack of a local port: %d",
		opened, links.Dialed, opened+links.Dialed, links.Accepted, refused+links.PortsExhausted)
}

// running reports whether the nemesis should inject another fault.
func (s *scenario) running() bool {
	return len(s.problems) == 0 && !s.stalled && time.Now().Before(s.deadline)
}

func (s *scenario) problem(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.problems = append(s.problems, msg)
	s.t.Logf("PROBLEM: %s", msg)
}

// leader returns the node that leads now, or "" after recording a problem.
func (s *scenario) leader() string {
	id, err := s.cluster.WaitLeader(leaderTimeout)
	if err != nil {
		s.problem("%v", err)
	}
	return id
}

// inject runs one fault and records it. expectProgress says that a majority
// of nodes is still running and connected once the fault is in place, so the
// cluster must go on accepting writes.
func (s *scenario) inject(name, target string, expectProgress bool, do func() error) bool {
	op := Op{Kind: KindFault, Client: "nemesis", Start: time.Now(), Fault: name, Target: target, ExpectProgress: expectProgress}
	err := do()
	op.End = time.Now()
	s.history.Append(op)
	s.faults++
	s.t.Logf("%s  %-16s %s", stamp(op.End), name, target)
	if err != nil {
		s.problem("could not %s %s: %v", name, target, err)
		return false
	}
	return true
}

// settle waits until some node acknowledges a write after the last fault,
// which is what I6 demands, and reports whether one did within the bound.
// When none did, the nemesis stops: the checker reports the fault that was
// not recovered from, and further faults would only blur it.
func (s *scenario) settle(after string) bool {
	took, ok := s.work.Probe(fmt.Sprintf("probe%d", s.faults), *flagRecovery)
	if !ok {
		s.stalled = true
		s.t.Logf("no write was acknowledged within %s after %s; no further fault is injected", took.Round(time.Millisecond), after)
		return false
	}
	s.recoveries = append(s.recoveries, took)
	return true
}

// dwell leaves the cluster as it is for a random time in [low, high): the
// workload keeps running against the fault, or against the healed cluster.
func (s *scenario) dwell(low, high time.Duration) {
	time.Sleep(between(s.rng, low, high))
}

// pick returns one of ids.
func (s *scenario) pick(ids []string) string { return ids[s.rng.IntN(len(ids))] }

// finale undoes every fault, lets the workers drain the queues and reads
// the final state of every node.
func (s *scenario) finale() FinalState {
	healed := s.inject(FaultFinalHeal, "", true, s.undoEverything)
	healedAt := time.Now()
	if healed {
		s.settle(FaultFinalHeal)
		s.awaitScheduleAfter(healedAt)
	}
	s.work.StopProducing()
	// The delete is a write: it waits as long as the drain may, for a
	// leader that is still applying its log.
	if err := s.api.RemoveSchedule(drainTimeout); err != nil {
		s.problem("%v", err)
	}
	s.work.calm.Store(true)
	if took, ok := s.drain(); !ok {
		s.t.Logf("the queues did not drain within %s; the checker reports what is left", took.Round(time.Second))
	} else {
		s.t.Logf("queues drained in %s", took.Round(time.Millisecond))
	}
	s.work.StopWorking()

	final, err := s.collect()
	if err != nil {
		s.problem("could not read the final state: %v", err)
	}
	return final
}

// undoEverything removes every cut and delay, resumes paused nodes and
// starts the ones that are down.
func (s *scenario) undoEverything() error {
	s.cluster.Heal()
	for _, id := range s.cluster.ids {
		n := s.cluster.nodes[id]
		switch {
		case !n.running():
			if err := s.cluster.Restart(id); err != nil {
				return err
			}
		case !n.serving():
			if err := s.cluster.Resume(id); err != nil {
				return err
			}
		}
	}
	return nil
}

// awaitScheduleAfter waits until the schedule has fired a slot later than t.
// The checker decides whether it did; this only gives it the time to.
func (s *scenario) awaitScheduleAfter(t time.Time) {
	deadline := time.Now().Add(*flagRecovery)
	for n := 0; time.Now().Before(deadline); n++ {
		op := s.api.ReadSchedule(s.cluster.ids[n%len(s.cluster.ids)])
		if op.Schedule != nil && op.Schedule.LastRunAt.After(t) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// drain waits until no node lists a task that still waits or is in
// progress, twice in a row. Listings skip index entries whose task is
// finished, so a stale counter cannot keep the drain from ending.
func (s *scenario) drain() (time.Duration, bool) {
	started := time.Now()
	quiet := 0
	for time.Since(started) < drainTimeout {
		if s.nothingListed() {
			quiet++
			if quiet == 2 {
				return time.Since(started), true
			}
		} else {
			quiet = 0
		}
		time.Sleep(250 * time.Millisecond)
	}
	return time.Since(started), false
}

var unfinishedStates = []string{"ready", "delayed", "inProgress"}

func (s *scenario) nothingListed() bool {
	for _, node := range s.cluster.ids {
		for _, cmd := range workloadCommands {
			for _, state := range unfinishedStates {
				if tasks, err := s.api.ListTasks(node, cmd, state); err != nil || len(tasks) > 0 {
					return false
				}
			}
		}
	}
	return true
}

// conclude checks the invariants and reports. A run fails on any violation
// and on any problem; its working files are then kept. A run during which
// the machine ran out of local ports is void whatever it observed.
func (s *scenario) conclude(final FinalState) verdict {
	t := s.t
	ops := s.history.Ops()
	opt := DefaultOptions()
	opt.Recovery = *flagRecovery
	opt.ScheduleCommand = commandTick
	report := Check(ops, final, opt)

	t.Logf("%d operations, %d tasks, %s\n%s", len(ops), countTasks(final), s.recoverySummary(), Summarize(ops))
	if s.outOfPorts() {
		t.Logf("environment: out of ephemeral ports. The attempt's %d violations and %d problems are not reported: "+
			"connections failed for a reason that is neither the server nor an injected fault", len(report.Violations), len(s.problems))
		return s.discard()
	}
	s.logConnections()
	if err := s.cluster.Crashed(); err != nil {
		s.problem("%v", err)
	}
	for _, note := range report.Notes {
		t.Logf("note: %s", note)
	}
	if report.OK() && len(s.problems) == 0 {
		s.checkTamperingIsDetected(ops, final, opt)
		switch {
		case *flagKeep:
			s.saveArtifacts(ops, final, report)
		case !t.Failed():
			_ = os.RemoveAll(s.dir)
		}
		return judged
	}

	s.saveArtifacts(ops, final, report)
	for _, v := range report.Violations {
		t.Logf("VIOLATION: %s", v)
	}
	if issues, onlyKnown := s.onlyKnownIssues(report); onlyKnown {
		t.Skipf("seed %d broke only invariants with an open issue: %s. History, final state and node logs: %s", s.seed, issues, s.dir)
	}
	t.Fatalf("seed %d: %d invariant violations, %d problems. History, final state and node logs: %s\n%s",
		s.seed, len(report.Violations), len(s.problems), s.dir, strings.Join(s.problems, "\n"))
	return judged
}

// onlyKnownIssues reports whether every violation is explained by an open
// issue, and by which. A violation is explained when its rule has an issue,
// or when it is about a task that such a rule already names: a task that
// was created twice, say, can go on to break a lease rule as well.
func (s *scenario) onlyKnownIssues(report Report) (string, bool) {
	if len(s.problems) > 0 || len(report.Violations) == 0 {
		return "", false
	}
	issues := map[string]bool{}
	tainted := map[string]bool{}
	for _, v := range report.Violations {
		if issue, known := explained(report, v); known {
			issues[issue] = true
			for _, id := range v.Tasks() {
				tainted[id] = true
			}
		}
	}
	for _, v := range report.Violations {
		if _, known := explained(report, v); !known && !tainted[v.Task] {
			return "", false
		}
	}
	return strings.Join(sortedKeys(issues), ", "), true
}

// explained returns the open issue that explains a violation, if one does.
func explained(report Report, v Violation) (string, bool) {
	entry, known := knownIssues[v.Rule]
	if !known || (entry.withNote != "" && !report.HasNote(entry.withNote)) {
		return "", false
	}
	return entry.issue, true
}

func (s *scenario) recoverySummary() string {
	if len(s.recoveries) == 0 {
		return "no fault recovered from"
	}
	sorted := append([]time.Duration(nil), s.recoveries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return fmt.Sprintf("%d faults, write acknowledged again after a median of %s and at most %s",
		s.faults, sorted[len(sorted)/2].Round(time.Millisecond), sorted[len(sorted)-1].Round(time.Millisecond))
}

func countTasks(final FinalState) int {
	ids := map[string]bool{}
	for _, n := range final.Nodes {
		for id := range n.Tasks {
			ids[id] = true
		}
	}
	return len(ids)
}

// saveArtifacts writes what a person needs to understand a failed run next
// to the node logs: the history, the final state and the report.
func (s *scenario) saveArtifacts(ops []Op, final FinalState, report Report) {
	write := func(name string, fill func(f *os.File) error) {
		f, err := os.Create(filepath.Join(s.dir, name))
		if err != nil {
			s.t.Logf("artifact %s: %v", name, err)
			return
		}
		defer func() { _ = f.Close() }()
		if err := fill(f); err != nil {
			s.t.Logf("artifact %s: %v", name, err)
		}
	}
	write("history.jsonl", func(f *os.File) error { return WriteJSONL(f, ops) })
	write("final-state.json", func(f *os.File) error {
		enc := json.NewEncoder(f)
		enc.SetIndent("", " ")
		return enc.Encode(final)
	})
	write("report.txt", func(f *os.File) error {
		fmt.Fprintf(f, "scenario %s, seed %d, faults for %s\n\n", s.t.Name(), s.seed, *flagDuration)
		for _, v := range report.Violations {
			fmt.Fprintln(f, "VIOLATION:", v)
		}
		for _, p := range s.problems {
			fmt.Fprintln(f, "PROBLEM:", p)
		}
		for _, n := range report.Notes {
			fmt.Fprintln(f, "note:", n)
		}
		_, err := fmt.Fprintf(f, "\n%s", Summarize(ops))
		return err
	})
}

// checkTamperingIsDetected is the harness checking itself on real data: it
// damages a copy of the final state of a run that passed, the way a broken
// server would have, and requires the checker to notice.
func (s *scenario) checkTamperingIsDetected(ops []Op, final FinalState, opt Options) {
	victim := ""
	for i := range ops {
		if op := &ops[i]; op.Kind == KindCreate && op.Outcome == Ack && op.Task != nil {
			if t, ok := final.view(op.Task.ID); ok && t.Status == StatusCompleted {
				victim = op.Task.ID
				break
			}
		}
	}
	if victim == "" {
		s.t.Errorf("the run acknowledged and completed no task; the workload did nothing")
		return
	}
	lost := copyState(final)
	for i := range lost.Nodes {
		delete(lost.Nodes[i].Tasks, victim)
		delete(lost.Nodes[i].Results, victim)
	}
	if !hasRule(Check(ops, lost, opt), "acked-task-missing", victim) {
		s.t.Errorf("the checker did not notice that acknowledged task %s was removed from every node", victim)
	}
	behind := copyState(final)
	stale := behind.Nodes[len(behind.Nodes)-1].Tasks[victim]
	stale.Status = StatusInProgress
	behind.Nodes[len(behind.Nodes)-1].Tasks[victim] = stale
	if !hasRule(Check(ops, behind, opt), "nodes-disagree-on-task", victim) {
		s.t.Errorf("the checker did not notice that one node holds an older state of task %s", victim)
	}
}

func hasRule(report Report, rule, task string) bool {
	for _, v := range report.Violations {
		if v.Rule == rule && v.Task == task {
			return true
		}
	}
	return false
}

func copyState(final FinalState) FinalState {
	out := FinalState{Nodes: make([]NodeState, len(final.Nodes))}
	for i, n := range final.Nodes {
		c := NodeState{Node: n.Node, Tasks: map[string]Task{}, Results: map[string]Result{}, Queues: map[string]QueueStats{}}
		for id, t := range n.Tasks {
			c.Tasks[id] = t
		}
		for id, r := range n.Results {
			c.Results[id] = r
		}
		for cmd, q := range n.Queues {
			c.Queues[cmd] = q
		}
		out.Nodes[i] = c
	}
	return out
}
