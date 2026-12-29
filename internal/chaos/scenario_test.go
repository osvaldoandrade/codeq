//go:build chaos && unix

package chaos

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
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

// unfair begins what a scenario says when its run was not a fair one: the machine
// or the harness kept it from its fault, and neither the server nor an injected
// fault is the reason. A scenario that failed with it is run again with its seed
// (docs/resilience.md, "When a nightly run is red").
const unfair = "environment: "

// knownIssues lists the checker rules whose violations an open issue
// explains, with that issue. A scenario whose only violations are known ones
// is reported as skipped, with the issues, so that the scenario keeps running
// and anything new still fails it. Remove an entry with the fix of its issue.
var knownIssues = map[string]string{
	// A repeated publish does not know the tasks of subscriptions that were deleted
	// since.
	ruleForgotten: "#1005",
}

// plan is what makes one scenario different from another.
type plan struct {
	// cluster is what the nodes run. The zero value runs the server under
	// test on every node.
	cluster clusterSpec
	// schedules are the commands of the schedules that exist from the start.
	// The nemesis creates the others, for a cluster that cannot have them when
	// it starts.
	schedules []string
	// ordered says that the ordered queue exists from the start. Like a schedule,
	// it is created by the nemesis if not.
	ordered bool
	// fanout says that the topics with subscriptions exist from the start, and
	// that clients publish to them. A cluster that begins with a release before
	// v0.9.0 cannot have them.
	fanout bool
	// tags are the build tags of the scenario, for the line that says how to
	// run it again: chaos when empty.
	tags string
	// seed is the seed of the run when it is not the one of -chaos.seed, and
	// again how to run it again when the usual line does not.
	seed  uint64
	again string
	// nemesis changes the cluster while the workload runs.
	nemesis func(s *scenario)
}

// scenario is one run: a cluster, its clients, and the nemesis's view.
type scenario struct {
	t        *testing.T
	seed     uint64
	dir      string
	env      *environment
	cluster  *Cluster
	history  *History
	receiver *receiver
	api      *api
	work     *workload
	rng      *rand.Rand
	deadline time.Time
	// shards is how many shards the cluster has. Zero means one.
	shards int

	// schedules are the commands of the schedules that were created, and ordered
	// says that the queue of commandOrdered is an ordered one.
	schedules []string
	ordered   bool
	// fanout says that clients publish to topics with subscriptions. again are the
	// messages of the nemesis that it has yet to send once more, and passed the
	// subscriptions that it has yet to delete. apart is how many of its messages
	// arrived while the shards had their leaders on different nodes.
	fanout bool
	again  []publishSpec
	passed []*subscribed
	apart  int

	// problems are failures of the run that are not broken invariants: a
	// fault the harness could not inject, a node that exited by itself.
	problems []string
	// recoveries are the times from each fault to the next acknowledged
	// write.
	recoveries []time.Duration
	faults     int
	// stalled is set when the cluster did not recover from a fault in time.
	stalled bool
	// installed and refused are how often the nodes installed a snapshot of a
	// leader and refused entries, all nodes together.
	installed, refused int
	// loss is set when the cluster was lost and restored from a backup.
	loss *Loss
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
	// A round of the soak is a subtest, whose name has a slash.
	name := strings.ReplaceAll(strings.TrimPrefix(t.Name(), "TestChaos_"), "/", "-")
	base := filepath.Join(root, fmt.Sprintf("%s-seed%d", name, seed))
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

// runScenario runs the nemesis against a cluster of the server under test.
func runScenario(t *testing.T, nemesis func(s *scenario)) {
	t.Helper()
	runPlan(t, plan{schedules: scheduleCommands, ordered: true, fanout: true, nemesis: nemesis})
}

// runPlan runs a scenario and reports its verdict. An attempt during
// which the operating system refused to open connections is void: it is
// never reported as a violation, and the scenario runs again once ports are
// available.
func runPlan(t *testing.T, p plan) {
	t.Helper()
	if p.cluster.binary == "" {
		p.cluster.binary = serverBinary(t)
	}
	p.tags = cmp.Or(p.tags, "chaos")
	const advice = "The scenario had no fair run; this says nothing about the server. " +
		"Closed connections hold their local port for up to a minute: let the machine rest and run it again."
	for attempt := 1; ; attempt++ {
		if attemptScenario(t, p) == judged {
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
func attemptScenario(t *testing.T, p plan) verdict {
	t.Helper()
	seed := cmp.Or(p.seed, *flagSeed)
	s := &scenario{
		t: t, seed: seed, dir: scenarioDir(t, seed), env: newEnvironment(*flagRate),
		history: &History{}, rng: stream(seed, "nemesis"), shards: p.cluster.shards,
	}
	// It outlives the cluster, whose nodes call it until they are killed.
	s.receiver = newReceiver(s.history)
	defer s.receiver.close()
	t.Logf("seed %d, faults for %s, links delayed by %s, at most %d requests per second, working files in %s",
		seed, *flagDuration, *flagLatency, *flagRate, s.dir)
	t.Logf("to run this scenario again: %s", cmp.Or(p.again, fmt.Sprintf("go test -tags %s -count=1 ./internal/chaos -run '^%s$' -chaos.seed=%d -chaos.duration=%s",
		p.tags, t.Name(), seed, *flagDuration)))

	cluster, err := startCluster(p.cluster, s.dir, s.env, *flagLatency, t.Logf)
	if err != nil {
		if outOfPorts(err) || s.env.exhausted.Load() > 0 {
			return s.discard()
		}
		t.Fatalf("start cluster: %v", err)
	}
	s.cluster = cluster
	defer cluster.Close()
	s.api = newAPI(cluster, s.history, s.receiver, s.env)
	defer s.api.close()
	for _, command := range p.schedules {
		if err := s.createSchedule(command); err != nil {
			if s.outOfPorts() {
				return s.discard()
			}
			t.Fatalf("%v", err)
		}
	}
	s.work = startWorkload(s.api, seed, cluster.ids)
	if err := s.warmUp(p); err != nil {
		s.work.StopProducing()
		s.work.StopWorking()
		if s.outOfPorts() {
			return s.discard()
		}
		t.Fatalf("%v", err)
	}

	s.deadline = time.Now().Add(*flagDuration)
	p.nemesis(s)
	final := s.finale()
	return s.conclude(final)
}

// warmUp waits for the first acknowledged write, before any fault, and creates the
// ordered queue and the topics with subscriptions if the scenario starts with them.
func (s *scenario) warmUp(p plan) error {
	if took, ok := s.work.Probe("warmup", *flagRecovery); !ok {
		return fmt.Errorf("the cluster acknowledged no write within %s of starting, before any fault", took.Round(time.Millisecond))
	}
	if p.ordered {
		if err := s.orderQueue(); err != nil {
			return err
		}
	}
	if p.fanout {
		return s.fanOut()
	}
	return nil
}

// orderQueue makes the queue of commandOrdered an ordered one and starts the
// producers that rely on its order. From then on the checker holds the queue to it.
//
// The topic is in the first shard, and a node that leads another shard hears of it up to
// 0.2 s later. With several shards one node leads them all here. Only an election without
// a fault in this very moment can let another leader deliver the first tasks as if the
// queue had no order: I12, right at the start of a run.
func (s *scenario) orderQueue() error {
	if err := s.api.CreateOrderedTopic(startTimeout); err != nil {
		return err
	}
	s.ordered = true
	s.work.startSequencers()
	return nil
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

// logLoad reports how busy the machine was, where the machine says so itself. A
// bound that was missed while it had more to run than it has CPUs says little
// about the server.
func (s *scenario) logLoad() {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return
	}
	if fields := strings.Fields(string(data)); len(fields) >= 3 {
		s.t.Logf("load of the machine over the last 1, 5 and 15 minutes: %s, with %d CPUs", strings.Join(fields[:3], " "), runtime.NumCPU())
	}
}

// createSchedule creates the schedule of a command. From then on the scenario
// waits for a slot of it after the last fault, removes it before the drain and
// checks what it did.
func (s *scenario) createSchedule(command string) error {
	if err := s.api.CreateSchedule(command, startTimeout); err != nil {
		return err
	}
	s.schedules = append(s.schedules, command)
	return nil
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

// leader returns the node that leads now, or "" after recording a problem. With
// several shards it is the node that leads them all, which the nodes take longer
// to agree on.
func (s *scenario) leader() string {
	id, err := s.cluster.WaitLeader(max(leaderTimeout, s.electionBound()))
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
		first := !s.stalled
		s.stalled = true
		s.t.Logf("no write was acknowledged within %s after %s; no further fault is injected", took.Round(time.Millisecond), after)
		if full := s.cluster.outgrown(); first && len(full) > 0 {
			s.problem(unfair+"the volumes are too small for this run: %s is full of what the node itself has written, and a leader there refuses new tasks as it should (scripts/chaos-volumes.sh takes a size)",
				strings.Join(full, ", "))
		}
		return false
	}
	s.recoveries = append(s.recoveries, took)
	return true
}

// probesPerShard is how many creates with names of their own ask each shard, on
// average, whether it takes writes. The names decide the shards, and the harness
// does not know how; with this many, a shard that gets none is one case in
// tens of thousands.
const probesPerShard = 8

// settleShards is settle for a cluster with several shards: after the last
// fault every shard has to acknowledge a write, not only the one that the probe
// of settle happens to ask. It sends creates with names of their own, many for
// each shard, to every node, and all of them have to be acknowledged in time.
func (s *scenario) settleShards(after string) bool {
	if !s.settle(after) {
		return false
	}
	var (
		started = time.Now()
		wg      sync.WaitGroup
		mu      sync.Mutex
		open    []string
	)
	for n := range probesPerShard * s.cluster.shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			spec := createSpec{Logical: fmt.Sprintf("shards-%d-%d", s.faults, n), Command: commandMain, Timeout: probeTimeout}
			spec.TaskID = "t-" + spec.Logical
			client := s.work.probes[s.cluster.ids[n%len(s.cluster.ids)]]
			for attempt := 0; time.Since(started) < *flagRecovery; attempt++ {
				if client.Create("probe", s.cluster.ids[(n+attempt)%len(s.cluster.ids)], spec).Outcome == Ack {
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			mu.Lock()
			open = append(open, spec.TaskID)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(open) > 0 {
		s.stalled = true
		s.problem("%d of %d creates with names of their own were not acknowledged within %s after %s, for example %s: a shard takes no writes",
			len(open), probesPerShard*s.cluster.shards, *flagRecovery, after, open[0])
		return false
	}
	return true
}

// pauseUnderOneLeader waits, in a cluster with several shards, until one node
// leads them all and the operator has paused a queue under it. The checker looks
// at no other pause of such a cluster (I10), and the faults that follow leave the
// shards with leaders on different nodes most of the time.
func (s *scenario) pauseUnderOneLeader() bool {
	return s.cluster.shards <= 1 || s.leaderThroughAPause("the start") != ""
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
		for _, command := range s.schedules {
			s.awaitScheduleAfter(command, healedAt)
		}
	}
	s.work.StopProducing()
	if healed && s.fanout {
		s.completeMessages()
	}
	// The delete is a write: it waits as long as the drain may, for a
	// leader that is still applying its log.
	for _, command := range s.schedules {
		if err := s.api.RemoveSchedule(command, drainTimeout); err != nil {
			s.problem("%v", err)
		}
	}
	s.work.calm.Store(true)
	if took, ok := s.drain(); !ok {
		s.t.Logf("the queues did not drain within %s; the checker reports what is left", took.Round(time.Second))
	} else {
		s.t.Logf("queues drained in %s", took.Round(time.Millisecond))
	}
	s.work.StopWorking()
	s.awaitCallbacks()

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
	if err := s.cluster.FreeAll(); err != nil {
		return err
	}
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

// awaitScheduleAfter waits until the schedule of a command has fired a slot
// later than t. The checker decides whether it did; this only gives it the time
// to. The schedule that fires every slot needs two of them, because the checker
// counts its tasks from one slot to the next.
func (s *scenario) awaitScheduleAfter(command string, t time.Time) {
	slots := 1
	if command == commandCatchUp {
		slots = 2
	}
	deadline := time.Now().Add(*flagRecovery)
	for n := 0; time.Now().Before(deadline); n++ {
		op := s.api.ReadSchedule(s.cluster.ids[n%len(s.cluster.ids)], command)
		if op.Schedule != nil && op.Schedule.LastRunAt.After(t) && len(op.Schedule.RecentRuns) >= slots {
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
		s.resumeQueues()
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

// resumeQueues resumes every queue that a node shows as paused. A pause that was
// still on its way when the operator gave up on it can arrive after the last
// resume.
func (s *scenario) resumeQueues() {
	for _, command := range slices.Concat(workloadCommands, s.work.pausedSubscriptions()) {
		for _, node := range s.cluster.ids {
			if q, err := s.api.QueueStats(node, command); err == nil && q.Paused {
				s.api.ResumeQueue("drain", node, command)
			}
		}
	}
}

var unfinishedStates = []string{"ready", "delayed", "inProgress"}

func (s *scenario) nothingListed() bool {
	for _, node := range s.cluster.ids {
		for _, cmd := range s.queues() {
			for _, state := range unfinishedStates {
				if tasks, err := s.api.ListTasks(node, cmd, state); err != nil || len(tasks) > 0 {
					return false
				}
			}
		}
	}
	return true
}

// awaitCallbacks waits until no node owes a callback. The checker decides whether
// all of them arrived; this only gives them the time to.
func (s *scenario) awaitCallbacks() {
	if s.work.callbacks.Load().since.IsZero() {
		return
	}
	owes := func(node string) bool {
		owed, _, err := s.api.CallbacksOwed(node)
		return owed || err != nil
	}
	for started := time.Now(); slices.ContainsFunc(s.cluster.ids, owes); time.Sleep(250 * time.Millisecond) {
		if time.Since(started) > drainTimeout {
			s.t.Logf("callbacks are still owed after %s; the checker reports the tasks", drainTimeout)
			return
		}
	}
}

// conclude checks the invariants and reports. A run fails on any violation
// and on any problem; its working files are then kept. A run during which
// the machine ran out of local ports is void whatever it observed.
func (s *scenario) conclude(final FinalState) verdict {
	t := s.t
	ops := s.history.Ops()
	opt := s.options()
	if s.loss != nil {
		s.checkLoss(ops, final)
		ops = s.loss.After(ops)
	}
	report, tally := Check(ops, final, opt), Summarize(ops, opt)

	t.Logf("%d operations, %d tasks, %s\n%s", len(ops), countTasks(final), s.recoverySummary(), tally)
	if s.outOfPorts() {
		t.Logf("environment: out of ephemeral ports. The attempt's %d violations and %d problems are not reported: "+
			"connections failed for a reason that is neither the server nor an injected fault", len(report.Violations), len(s.problems))
		return s.discard()
	}
	s.logConnections()
	s.logLoad()
	s.logRaftCounts()
	if err := s.cluster.Crashed(); err != nil {
		s.problem("%v", err)
	}
	for _, note := range report.Notes {
		t.Logf("note: %s", note)
	}
	if report.OK() && len(s.problems) == 0 {
		if tally.Batched == 0 {
			t.Errorf("no create was acknowledged in a batch; the batches did nothing")
		}
		s.checkTamperingIsDetected(ops, final, opt)
		s.checkForgedDeliveryIsDetected(ops, final, opt)
		s.checkForgedClaimIsDetected(ops, final, opt)
		s.checkCrowdedKeyIsDetected(ops, final, opt)
		s.checkBrokenOrderIsDetected(ops, final, opt)
		s.checkLostCallbackIsDetected(ops, final, opt)
		if s.fanout {
			s.checkLostCopyIsDetected(ops, final, opt)
			s.checkLateCopyIsDetected(ops, final, opt)
		}
		switch {
		case *flagKeep:
			s.saveArtifacts(ops, final, report)
		case !t.Failed():
			_ = os.RemoveAll(s.dir)
		}
		if t.Failed() {
			s.reportRow(len(ops), countTasks(final), "**failed**: the run did not test what it is for")
		} else {
			s.reportRow(len(ops), countTasks(final), "passed")
		}
		return judged
	}

	s.saveArtifacts(ops, final, report)
	for _, v := range report.Violations {
		t.Logf("VIOLATION: %s", v)
	}
	if why := s.unfairRun(); why != "" {
		s.reportRow(len(ops), countTasks(final), "**failed**: no fair run")
		t.Fatalf("%sseed %d had no fair run: %s\nRun it again with its seed. What it reported besides, of %d violations and %d problems, "+
			"says something about the server only if it shows again. History, final state and node logs: %s",
			unfair, s.seed, why, len(report.Violations), len(s.problems), s.dir)
	}
	if issues, onlyKnown := s.onlyKnownIssues(report); onlyKnown {
		s.reportRow(len(ops), countTasks(final), "skipped: "+issues)
		t.Skipf("seed %d broke only invariants with an open issue: %s. History, final state and node logs: %s", s.seed, issues, s.dir)
	}
	s.reportRow(len(ops), countTasks(final), fmt.Sprintf("**failed**: %d violations, %d problems", len(report.Violations), len(s.problems)))
	t.Fatalf("seed %d: %d invariant violations, %d problems. History, final state and node logs: %s\n%s",
		s.seed, len(report.Violations), len(s.problems), s.dir, strings.Join(s.problems, "\n"))
	return judged
}

// unfairRun returns why the run was not a fair one, and "" when it was.
func (s *scenario) unfairRun() string {
	for _, problem := range s.problems {
		if why, found := strings.CutPrefix(problem, unfair); found {
			return why
		}
	}
	return ""
}

// options are what the checker has to know of this run.
func (s *scenario) options() Options {
	opt := DefaultOptions()
	opt.Recovery, opt.Shards = *flagRecovery, s.shards
	opt.CallbacksSince = s.work.callbacks.Load().since
	for _, command := range s.schedules {
		if command == commandCatchUp {
			opt.CatchUpCommand = command
		} else {
			opt.ScheduleCommand = command
		}
	}
	if s.ordered {
		opt.OrderedCommand = commandOrdered
	}
	return opt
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
		if issue, known := knownIssues[v.Rule]; known {
			issues[issue] = true
			for _, id := range v.Tasks() {
				tainted[id] = true
			}
		}
	}
	for _, v := range report.Violations {
		if _, known := knownIssues[v.Rule]; !known && !tainted[v.Task] {
			return "", false
		}
	}
	return strings.Join(sortedKeys(issues), ", "), true
}

// logRaftCounts logs how often each node installed a snapshot of a leader and how
// often it refused entries, and keeps the sums for the report.
func (s *scenario) logRaftCounts() {
	installed, refused := s.cluster.raftCounts()
	byNode := make([]string, len(s.cluster.ids))
	for i, id := range s.cluster.ids {
		byNode[i] = fmt.Sprintf("%s %d and %d", id, installed[i], refused[i])
		s.installed, s.refused = s.installed+installed[i], s.refused+refused[i]
	}
	s.t.Logf("snapshots of a leader that a node installed, and entries that it refused for want of the one before them: %s", strings.Join(byNode, ", "))
}

// reportHeader is the head of the table that -chaos.report fills.
const reportHeader = "| Scenario | Seed | Faults for | Operations | Tasks | Faults | A write was acknowledged again after (median, longest) | Snapshots installed | Entries refused | Result |\n|---|---|---|---|---|---|---|---|---|---|\n"

// reportRow adds the row of this run to the file of -chaos.report.
func (s *scenario) reportRow(ops, tasks int, result string) {
	if *flagReport == "" {
		return
	}
	recovered := "-"
	if n := len(s.recoveries); n > 0 {
		sorted := slices.Sorted(slices.Values(s.recoveries))
		recovered = fmt.Sprintf("%s, %s", sorted[n/2].Round(time.Millisecond), sorted[n-1].Round(time.Millisecond))
	}
	row := fmt.Sprintf("| `%s` | %d | %s | %d | %d | %d | %s | %d | %d | %s |\n",
		s.t.Name(), s.seed, *flagDuration, ops, tasks, s.faults, recovered, s.installed, s.refused, result)
	if _, err := os.Stat(*flagReport); err != nil {
		row = reportHeader + row
	}
	f, err := os.OpenFile(*flagReport, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		s.t.Logf("report: %v", err)
		return
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(row); err != nil {
		s.t.Logf("report: %v", err)
	}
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
		_, err := fmt.Fprintf(f, "\n%s", Summarize(ops, s.options()))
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
	if len(behind.Nodes) > 1 && !hasRule(Check(ops, behind, opt), "nodes-disagree-on-task", victim) {
		s.t.Errorf("the checker did not notice that one node holds an older state of task %s", victim)
	}
	s.checkSecondTaskIsDetected(ops, final, opt)
}

// checkSecondTaskIsDetected gives the first recorded slot of the schedule that
// fires every slot a second task, as a leader would that fires it again. Only
// what the reads recorded can give that task away, so this also shows that they
// recorded enough.
func (s *scenario) checkSecondTaskIsDetected(ops []Op, final FinalState, opt Options) {
	fired := firstRecordedTask(ops, opt.CatchUpCommand)
	again, ok := final.view(fired)
	if !ok {
		s.t.Errorf("no read of the schedule of %s names a task; the schedule did nothing", opt.CatchUpCommand)
		return
	}
	again.ID, again.CreatedAt = fired+"-again", again.CreatedAt.Add(time.Microsecond)
	twice := copyState(final)
	for i := range twice.Nodes {
		twice.Nodes[i].Tasks[again.ID] = again
	}
	if !hasRule(Check(ops, twice, opt), "more-tasks-than-slots", again.ID) {
		s.t.Errorf("the checker did not notice a second task for the slot of task %s", fired)
	}
}

// firstRecordedTask returns the task of the earliest slot that a read of the
// schedule of a command names.
func firstRecordedTask(ops []Op, command string) string {
	var first SlotRun
	for i := range ops {
		if ops[i].Command != command || ops[i].Schedule == nil {
			continue
		}
		for _, run := range ops[i].Schedule.RecentRuns {
			if run.TaskID != "" && (first.TaskID == "" || run.Slot.Before(first.Slot)) {
				first = run
			}
		}
	}
	return first.TaskID
}

// checkForgedDeliveryIsDetected does the same with the history: it moves a
// delivery into a pause of the run, and requires the checker to notice. A run
// without a pause has not tested I10 at all, which only a cluster that refuses
// pauses to the end may cause.
func (s *scenario) checkForgedDeliveryIsDetected(ops []Op, final FinalState, opt Options) {
	held := newChecker(ops, final, opt).pauses()
	if len(held) == 0 {
		if refuses(ops, KindPauseQueue) {
			s.t.Logf("the cluster offers no pause of a queue; the run says nothing about I10")
		} else {
			s.t.Errorf("no pause of a queue was confirmed, or with several shards none while one node led them all; the run says nothing about I10")
		}
		return
	}
	for i := range ops {
		if ops[i].Kind != KindClaim || ops[i].Outcome != Ack || ops[i].Task == nil {
			continue
		}
		forged, task := append([]Op(nil), ops...), *ops[i].Task
		task.Command = held[0].command
		forged[i].Task, forged[i].Start, forged[i].End = &task, held[0].from, held[0].from
		if !hasRule(Check(forged, final, opt), "paused-queue-delivered", task.ID) {
			s.t.Errorf("the checker did not notice a delivery of task %s from a paused queue", task.ID)
		}
		return
	}
}

// checkForgedClaimIsDetected lets a worker claim a task after its cancel was
// answered CANCELLED, and requires the checker to notice. A run without such a
// cancel has not tested I11, which only a cluster that refuses cancels to the end
// may cause.
func (s *scenario) checkForgedClaimIsDetected(ops []Op, final FinalState, opt Options) {
	var cancel *Op
	claim := -1
	for i := range ops {
		switch op := &ops[i]; {
		case op.Outcome != Ack || op.Task == nil:
		case op.Kind == KindCancel && op.Task.Status == StatusCancelled:
			cancel = op
		case op.Kind == KindClaim:
			claim = i
		}
	}
	if cancel == nil || claim < 0 {
		if refuses(ops, KindCancel) {
			s.t.Logf("the cluster cancels no task; the run says nothing about I11")
		} else {
			s.t.Errorf("no task was cancelled while it waited; the withdrawers did nothing")
		}
		return
	}
	forged := append([]Op(nil), ops...)
	forged[claim].Task = cancel.Task
	forged[claim].Start, forged[claim].End = cancel.End.Add(time.Millisecond), cancel.End.Add(2*time.Millisecond)
	if !hasRule(Check(forged, final, opt), "delivered-after-cancel", cancel.TaskID) {
		s.t.Errorf("the checker did not notice a delivery of the cancelled task %s", cancel.TaskID)
	}
}

// checkCrowdedKeyIsDetected hands out, together with a task of a concurrency key, as
// many others of the key as may be in progress at once, and requires the checker to
// notice the one that is too many.
func (s *scenario) checkCrowdedKeyIsDetected(ops []Op, final FinalState, opt Options) {
	c := newChecker(ops, final, opt)
	holds := c.keyHolds()
	if len(holds) == 0 {
		s.t.Errorf("no task with a concurrency key was delivered; the crowd and the sequencers did nothing")
		return
	}
	claim := holds[0][0].claim
	forged := append([]Op(nil), ops...)
	for n := range c.keyLimit(claim.Task) {
		more, task := *claim, *claim.Task
		task.ID = fmt.Sprintf("%s-more-%d", task.ID, n+1)
		more.Task, more.Delivery = &task, fmt.Sprintf("%s-more-%d", claim.Delivery, n+1)
		forged = append(forged, more)
	}
	if !hasRule(Check(forged, final, opt), "key-over-its-limit", claim.Task.ID) {
		s.t.Errorf("the checker did not notice one task too many of the key of task %s", claim.Task.ID)
	}
}

// checkBrokenOrderIsDetected hands out a task of the ordered queue before the one
// in front of it has ended, and requires the checker to notice.
func (s *scenario) checkBrokenOrderIsDetected(ops []Op, final FinalState, opt Options) {
	c := newChecker(ops, final, opt)
	for _, line := range c.sequences() {
		for i, later := range line {
			for _, earlier := range line[:i] {
				if later.delivered.IsZero() || earlier.alive == nil || !earlier.answered.Before(later.sent) {
					continue
				}
				forged := append([]Op(nil), ops...)
				claim := &forged[slices.IndexFunc(ops, func(op Op) bool {
					return op.Kind == KindClaim && op.Task != nil && op.Task.ID == later.task.ID && op.End.Equal(later.delivered)
				})]
				claim.End = earlier.alive.Start.Add(-time.Millisecond)
				claim.Start = claim.End.Add(-time.Millisecond)
				if !hasRule(Check(forged, final, opt), "delivered-out-of-order", later.task.ID) {
					s.t.Errorf("the checker did not notice that task %s was delivered before %s had ended", later.task.ID, earlier.task.ID)
				}
				return
			}
		}
	}
	s.t.Errorf("no two tasks of a key of the ordered queue were delivered one after the other; the sequencers did nothing")
}

// checkLostCallbackIsDetected takes the callbacks that were accepted for one task
// out of the history, and requires the checker to notice. A run without one has not
// tested I13, which only a cluster that keeps no callbacks to the end may cause.
func (s *scenario) checkLostCallbackIsDetected(ops []Op, final FinalState, opt Options) {
	if opt.CallbacksSince.IsZero() {
		if s.work.callbacks.Load().refused {
			s.t.Logf("the cluster does not keep the callbacks it owes; the run says nothing about I13")
		} else {
			s.t.Errorf("the nodes never said which callbacks they owe")
		}
		return
	}
	accepted := func(op Op) bool { return op.Kind == KindCallback && op.Outcome == Ack }
	told := slices.IndexFunc(ops, func(op Op) bool {
		t, ok := final.view(op.TaskID)
		return accepted(op) && ok && owesCallback(t, opt)
	})
	if told < 0 {
		s.t.Errorf("no receiver was told of the end of a task; the server sent nothing")
		return
	}
	victim := ops[told].TaskID
	lost := slices.DeleteFunc(slices.Clone(ops), func(op Op) bool { return accepted(op) && op.TaskID == victim })
	if !hasRule(Check(lost, final, opt), "callback-lost", victim) {
		s.t.Errorf("the checker did not notice that no callback was accepted for task %s", victim)
	}
}

// refuses reports whether the server refused the last request of a kind because
// the cluster does not do what it asks for: not before a later cluster version,
// or, with a release that has no such route, not at all.
func refuses(ops []Op, kind Kind) bool {
	refused := false
	for i := range ops {
		if op := &ops[i]; op.Kind == kind {
			refused = op.Error == featureUnavailable || op.Status == http.StatusNotFound && op.Error != codeTaskNotFound
		}
	}
	return refused
}

func hasRule(report Report, rule, task string) bool {
	for _, v := range report.Violations {
		if v.Rule == rule && slices.Contains(v.Tasks(), task) {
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
