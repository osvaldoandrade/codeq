//go:build chaos && linux

package chaos

import (
	"flag"
	"fmt"
	"net/http"
	"os/exec"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
)

var flagClock = flag.Bool("chaos.clock", false, "let TestChaos_ClockSteps set the clock of this machine with sudo; only on a machine of its own, as a runner of CI")

// The clock of a machine is set: by an operator, by a time service that has
// been away, by a virtual machine that was moved. codeQ keeps the end of a
// lease, the moment a delayed task becomes ready and the slots of a schedule as
// instants of that clock, so a step moves all of them at once. Raft measures
// its heartbeats and its lease on a clock that no step moves.
//
// A step cannot be given to one node: a Go program reads the clock without the
// C library, so a preloaded library as libfaketime sees none of it, and Linux
// has no clock of its own for a process that the wall clock belongs to. So the
// scenario sets the clock of the whole machine, which all nodes share. That is
// a step for the cluster as a whole and not a difference between its nodes.
//
// It runs alone on the cluster, without the workload of the other scenarios,
// because their checker compares the times of the server with one another and
// takes a lease to last as long as it was granted for.

// machineClock sets the clock of the machine and remembers by how much, so
// that the test leaves it as it found it.
type machineClock struct {
	t     *testing.T
	moved time.Duration
	// taken is when the scenario took the clock: by the clock itself, and with
	// the reading of the clock that no step moves.
	taken time.Time
}

// takeClock stops what would set the clock back, and puts everything back at
// the end of the test.
func takeClock(t *testing.T) *machineClock {
	t.Helper()
	c := &machineClock{t: t, taken: time.Now()}
	sudo := func(args ...string) {
		if out, err := exec.Command("sudo", append([]string{"-n"}, args...)...).CombinedOutput(); err != nil {
			t.Logf("sudo %v: %v %s", args, err, out)
		}
	}
	sudo("timedatectl", "set-ntp", "false")
	sudo("systemctl", "stop", "chronyd", "chrony", "systemd-timesyncd")
	t.Cleanup(func() {
		if c.moved != 0 {
			c.step(-c.moved)
		}
		sudo("timedatectl", "set-ntp", "true")
		sudo("systemctl", "start", "chrony")
	})
	return c
}

// step moves the clock by d.
func (c *machineClock) step(d time.Duration) {
	c.t.Helper()
	to := time.Now().Add(d)
	out, err := exec.Command("sudo", "-n", "date", "-s", fmt.Sprintf("@%d.%09d", to.Unix(), to.Nanosecond())).CombinedOutput()
	if err != nil {
		c.t.Fatalf(unfair+"the clock of the machine cannot be set: %v %s", err, out)
	}
	// time.Now reads the clock anew; Sub would use the clock that no step moves.
	if off := time.Now().Round(0).Sub(to.Round(0)); off < -time.Second || off > time.Second {
		c.t.Fatalf(unfair+"the clock of the machine was set by %s and is %s off right away: something else sets it too", d, off)
	}
	c.moved += d
	c.t.Logf("%s  the clock of the machine is moved by %s, %s in all", stamp(time.Now()), d, c.moved)
}

// untouched fails the scenario when the clock is not where its steps have put
// it: a time service or the host of the machine has set it too, and what the
// scenario saw of the cluster then says nothing.
func (c *machineClock) untouched(when string) {
	c.t.Helper()
	// Round drops the reading of the clock that no step moves, so that Sub
	// measures the clock itself; Since measures the other one.
	off := time.Now().Round(0).Sub(c.taken.Round(0)) - time.Since(c.taken) - c.moved
	if off < -2*time.Second || off > 2*time.Second {
		c.t.Fatalf(unfair+"%s the clock of the machine is %s from where the scenario has set it, so something else has set it too. "+
			"The scenario had no fair run; this and what it reported before say nothing about the server.", when, off.Round(time.Millisecond))
	}
}

// clockRun is the cluster of the scenario and what it asks of it.
type clockRun struct {
	t      *testing.T
	api    *api
	c      *Cluster
	leader string
	term   float64
}

func (r *clockRun) raftTerm(node string) float64 {
	return metric.Scrape(r.t, r.c.nodes[node].url()).Total("codeq_raft_term", map[string]string{"shard": "0"})
}

// eventually polls until ok or the time is over.
func eventually(within time.Duration, ok func() bool) bool {
	for deadline := time.Now().Add(within); ; time.Sleep(100 * time.Millisecond) {
		if ok() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// create makes a task and returns its ID.
func (r *clockRun) create(spec createSpec) string {
	r.t.Helper()
	var op Op
	if !eventually(*flagRecovery, func() bool {
		op = r.api.Create("clock", r.leader, spec)
		return op.Outcome == Ack && op.Task != nil
	}) {
		r.t.Fatalf("create %+v: %d %s", spec, op.Status, op.Error)
	}
	return op.Task.ID
}

// claim asks for a task of a command and returns its ID, or "".
func (r *clockRun) claim(worker int, command string, lease int) string {
	body := map[string]any{"commands": []string{command}, "leaseSeconds": lease, "waitSeconds": 0}
	ans := r.api.send(r.leader, http.MethodPost, "/v1/codeq/tasks/claim", workerToken(worker), body, requestTimeout)
	if task := decodeTask(&ans); task != nil {
		return task.ID
	}
	return ""
}

// finish sends the result of a task and returns the status of the answer.
func (r *clockRun) finish(worker int, id string) int {
	body := map[string]any{"status": StatusCompleted, "result": map[string]any{"token": "clock"}}
	return r.api.send(r.leader, http.MethodPost, taskPath(id, "result"), workerToken(worker), body, requestTimeout).status
}

// schedule creates a schedule that fires every five seconds and waits for its
// first task.
func (r *clockRun) schedule(command string, catchUp map[string]any) {
	r.t.Helper()
	spec := map[string]any{"cron": "@every 5s", "command": command, "payload": map[string]any{"tick": true}, "maxAttempts": maxAttempts}
	if catchUp != nil {
		spec["catchUp"] = catchUp
	}
	if err := r.api.untilAccepted(startTimeout, http.MethodPut, schedulePath(command), spec); err != nil {
		r.t.Fatal(err)
	}
	if !eventually(20*time.Second, func() bool { return r.fired(command) > 0 }) {
		r.t.Fatalf("the schedule of %s has not fired within 20 s", command)
	}
}

// fired returns how many tasks a schedule has made; nobody claims them.
func (r *clockRun) fired(command string) int {
	q, err := r.api.QueueStats(r.leader, command)
	if err != nil {
		return -1
	}
	return int(q.Ready)
}

// settled waits until a schedule has made no task for three seconds, and
// returns how many it has made.
func (r *clockRun) settled(command string) int {
	last, since := r.fired(command), time.Now()
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline) && time.Since(since) < 3*time.Second; time.Sleep(200 * time.Millisecond) {
		if now := r.fired(command); now != last {
			last, since = now, time.Now()
		}
	}
	return last
}

// oneTaskForEachSlot requires that the record of a schedule names no slot
// twice and no task for two slots.
func (r *clockRun) oneTaskForEachSlot(command, when string) {
	r.t.Helper()
	view := r.api.ReadSchedule(r.leader, command).Schedule
	if view == nil {
		r.t.Errorf("%s: the schedule of %s cannot be read", when, command)
		return
	}
	slots, tasks := map[int64]string{}, map[string]int64{}
	for _, run := range view.RecentRuns {
		if run.TaskID == "" {
			continue
		}
		if other, twice := slots[run.Slot.Unix()]; twice && other != run.TaskID {
			r.t.Errorf("%s: the slot of %s of the schedule of %s has the tasks %s and %s", when, stamp(run.Slot), command, other, run.TaskID)
		}
		if slot, twice := tasks[run.TaskID]; twice && slot != run.Slot.Unix() {
			r.t.Errorf("%s: task %s of the schedule of %s stands for two slots", when, run.TaskID, command)
		}
		slots[run.Slot.Unix()], tasks[run.TaskID] = run.TaskID, run.Slot.Unix()
	}
}

// sameLeader requires that a step of the clock has ended no leadership: Raft
// does not measure with the clock that was set.
func (r *clockRun) sameLeader(when string) {
	r.t.Helper()
	time.Sleep(5 * raftElectionMS * time.Millisecond)
	if leaders := r.c.leaders(r.c.ids); len(leaders) != 1 || leaders[0] != r.leader {
		r.t.Errorf("%s: %v lead, and before the clock was set it was %s", when, leaders, r.leader)
		return
	}
	if term := r.raftTerm(r.leader); term != r.term {
		r.t.Errorf("%s: %s leads in term %.0f, and before the clock was set in term %.0f: there was an election", when, r.leader, term, r.term)
	}
}

// TestChaos_ClockSteps sets the clock of the machine forward by half an hour and
// back, back by two hours and forward again, and forward by two hours, and
// looks each time at what depends on the clock.
func TestChaos_ClockSteps(t *testing.T) {
	if !*flagClock {
		t.Skip("the scenario sets the clock of the machine, so it runs only where it is told that it may: -chaos.clock (docs/resilience.md)")
	}
	env := newEnvironment(*flagRate)
	cluster, err := startCluster(clusterSpec{binary: serverBinary(t)}, scenarioDir(t, *flagSeed), env, *flagLatency, t.Logf)
	if err != nil {
		t.Fatalf("start cluster: %v", err)
	}
	defer cluster.Close()
	// Half of the creates name a webhook, as in the other scenarios. Nobody here
	// asks whether the callbacks arrive.
	history := &History{}
	callbacks := newReceiver(history)
	defer callbacks.close()
	a := newAPI(cluster, history, callbacks, env)
	defer a.close()
	leader, err := cluster.WaitLeader(startTimeout)
	if err != nil {
		t.Fatal(err)
	}
	r := &clockRun{t: t, api: a, c: cluster, leader: leader}
	r.term = r.raftTerm(leader)

	const (
		keys, ticks, catchUps = "clock-key", "clock-tick", "clock-catch-up"
		most                  = 100 // slots that the schedule with catchUp all makes up for
	)
	r.schedule(ticks, nil)
	r.schedule(catchUps, map[string]any{"policy": "all", "max": most})

	// A task with an idempotency key that is finished: its key has to go on
	// naming it, whatever the clock says, for as long as the task is kept.
	keyed := r.create(createSpec{Logical: "keyed", Command: keys, IdemKey: "clock-key-1"})
	if got := r.claim(0, keys, 30); got != keyed || r.finish(0, keyed) != http.StatusOK {
		t.Fatalf("the task with the key was not claimed and finished: claimed %q", got)
	}

	clock := takeClock(t)
	// ahead is the furthest the clock has been: every slot of a schedule up to
	// there has been dealt with.
	var ahead time.Duration
	for n, step := range []time.Duration{30 * time.Minute, -30 * time.Minute, -2 * time.Hour, 2 * time.Hour, 2 * time.Hour} {
		when := fmt.Sprintf("after step %d, by %s", n+1, step)

		// What is under way when the clock is set: a task in the hands of a
		// worker for five minutes, and one that is to wait for an hour.
		leases, delays := fmt.Sprintf("clock-lease-%d", n), fmt.Sprintf("clock-delay-%d", n)
		held := r.create(createSpec{Logical: leases, Command: leases})
		if got := r.claim(0, leases, 300); got != held {
			t.Fatalf("%s: claimed %q, want the task %s", when, got, held)
		}
		waiting := r.create(createSpec{Logical: delays, Command: delays, DelaySeconds: 3600})
		r.settled(catchUps)
		ticked, caught := r.fired(ticks), r.fired(catchUps)

		clock.step(step)
		fresh := clock.moved > ahead
		ahead = max(ahead, clock.moved)

		r.sameLeader(when)
		_ = r.create(createSpec{Logical: fmt.Sprintf("after-%d", n), Command: "clock-write"})
		if op := a.Create("clock", leader, createSpec{Logical: "keyed", Command: keys, IdemKey: "clock-key-1"}); op.Outcome != Ack || op.Task == nil || op.Task.ID != keyed {
			t.Errorf("%s: a create with the key of task %s was answered %d %s with %+v", when, keyed, op.Status, op.Error, op.Task)
		}

		// The lease. Whoever the cluster takes for the holder finishes the
		// task, and nobody else does.
		again := ""
		eventually(10*time.Second, func() bool { again = r.claim(1, leases, 300); return again != "" })
		first, second := r.finish(0, held), 0
		if again == held {
			second = r.finish(1, held)
		}
		switch {
		case again != "" && again != held:
			t.Errorf("%s: the second worker got task %s of a queue that holds only %s", when, again, held)
		case first == http.StatusOK && second == http.StatusOK:
			t.Errorf("%s: both workers finished task %s", when, held)
		case first != http.StatusOK && second != http.StatusOK:
			t.Errorf("%s: nobody could finish task %s: the first worker was answered %d, the second %d (it was given the task: %t)", when, held, first, second, again == held)
		}
		t.Logf("%s: the lease of 300 s was ended by the step: %t", when, again == held)

		// The task that was to wait for an hour.
		ready := eventually(10*time.Second, func() bool { return r.claim(2, delays, 30) == waiting })
		switch {
		case step >= time.Hour && !ready:
			t.Errorf("%s: the task that was delayed by an hour is not handed out, although its hour is over by the clock", when)
		case step < time.Hour && ready:
			t.Errorf("%s: the task that was delayed by an hour was handed out", when)
		case ready && r.finish(2, waiting) != http.StatusOK:
			t.Errorf("%s: the delayed task %s could not be finished", when, waiting)
		}

		// The schedules. Where the clock has not been before, the one with the
		// defaults goes on as after an outage, with a task or two, and the other
		// one makes up for its slots, as many as it is allowed. Where it has
		// been, every slot has its task already: at most the one that was under
		// way when the clock was set is still made, in the twenty seconds and
		// more that have passed since, which are four slots.
		tickedNow, caughtNow := r.settled(ticks), r.settled(catchUps)
		t.Logf("%s: the schedule with the defaults made %d tasks, the one that catches up %d", when, tickedNow-ticked, caughtNow-caught)
		if fresh {
			if tickedNow-ticked > 10 {
				t.Errorf("%s: the schedule with the defaults made %d tasks for the time that was skipped", when, tickedNow-ticked)
			}
			if made := caughtNow - caught; made < most/2 || made > most+10 {
				t.Errorf("%s: the schedule that catches up made %d tasks; it makes up for %d slots at most, and more than that were skipped", when, made, most)
			}
		} else if tickedNow-ticked > 1 || caughtNow-caught > 1 {
			t.Errorf("%s: the schedules made %d and %d tasks for slots that have theirs", when, tickedNow-ticked, caughtNow-caught)
		}
		r.oneTaskForEachSlot(ticks, when)
		r.oneTaskForEachSlot(catchUps, when)
		clock.untouched(when)
	}
}
