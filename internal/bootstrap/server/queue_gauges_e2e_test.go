package server

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// notInThisTest is a number of seconds after which a task is due or a lease ends.
const notInThisTest = 3600

// queueState is what the gauges and the admin route both say about a queue.
type queueState struct {
	ready, delayed, inProgress, dlq float64
	paused                          bool
}

// queueGaugeNames are the metrics that these tests read from a node.
var queueGaugeNames = []string{"codeq_queue_tasks", "codeq_queue_oldest_ready_age_seconds", "codeq_queue_paused", "codeq_queue_depth"}

// scraped is one scrape of each of some nodes.
type scraped []metric.Samples

func scrapeAll(t *testing.T, nodes ...finishedClient) scraped {
	t.Helper()
	var all scraped
	for _, n := range nodes {
		all = append(all, metric.Scrape(t, strings.TrimSuffix(n.url, "/v1/codeq"), queueGaugeNames...))
	}
	return all
}

// state adds up what the nodes say about a queue.
func (all scraped) state(command string) queueState {
	sum := func(name string, labels map[string]string) (total float64) {
		labels["command"] = command
		for _, samples := range all {
			total += samples.Total(name, labels)
		}
		return total
	}
	in := func(state string) float64 { return sum("codeq_queue_tasks", map[string]string{"state": state}) }
	return queueState{
		ready: in("ready"), delayed: in("delayed"), inProgress: in("in_progress"), dlq: in("dlq"),
		paused: sum("codeq_queue_paused", map[string]string{}) == 1,
	}
}

// age is how long the oldest task of a queue waits, on the node where it is the most.
func (all scraped) age(command string) float64 {
	age := 0.0
	for _, samples := range all {
		age = max(age, samples.Total("codeq_queue_oldest_ready_age_seconds", map[string]string{"command": command}))
	}
	return age
}

// expectGauges waits until the gauges of the nodes say about each queue what is wanted,
// and holds the admin route of the first one to the same.
func expectGauges(t *testing.T, when string, want map[string]queueState, nodes ...finishedClient) {
	t.Helper()
	var wrong []string
	if !wait.Poll(wait.DefaultTimeout, func() bool {
		wrong = nil
		all := scrapeAll(t, nodes...)
		for _, command := range slices.Sorted(maps.Keys(want)) {
			var stats domain.QueueStats
			nodes[0].call(http.StatusOK, http.MethodGet, "/admin/queues/"+command, "", &stats)
			gauges, route := all.state(command), queueState{float64(stats.Ready), float64(stats.Delayed), float64(stats.InProgress), float64(stats.DLQ), stats.Paused}
			if gauges != want[command] || route != want[command] {
				wrong = append(wrong, fmt.Sprintf("%s: the gauges say %+v and the admin route %+v, want %+v", command, gauges, route, want[command]))
			}
		}
		return len(wrong) == 0
	}) {
		t.Fatalf("%s:\n%s", when, strings.Join(wrong, "\n"))
	}
}

// fill creates n tasks of a queue, with more fields if there are any.
func (c finishedClient) fill(command string, n int, fields string) {
	c.t.Helper()
	for range n {
		c.call(http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":%q,"payload":{}%s}`, command, fields), nil)
	}
}

// take claims a task of a queue and returns its ID. It waits for one that is delayed.
func (c finishedClient) take(command string, leaseSeconds int) string {
	c.t.Helper()
	var task domain.Task
	c.call(http.StatusOK, http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q],"leaseSeconds":%d,"waitSeconds":20}`, command, leaseSeconds), &task)
	return task.ID
}

// queueWay is something that can happen to the tasks of a queue.
type queueWay struct {
	happens func(c finishedClient, command string)
	leaves  queueState
}

func queueWays() map[string]queueWay {
	later := fmt.Sprintf(`,"delaySeconds":%d`, notInThisTest)
	// back has a worker give back one task of three.
	back := func(how, body string) func(finishedClient, string) {
		return func(c finishedClient, command string) {
			c.fill(command, 3, "")
			c.end(c.take(command, notInThisTest), how, body)
		}
	}
	die := func(c finishedClient, command string) string {
		c.fill(command, 1, `,"maxAttempts":1`)
		id := c.take(command, notInThisTest)
		c.end(id, "nack", `{"reason":"boom"}`)
		return id
	}
	return map[string]queueWay{
		"Created":         {func(c finishedClient, command string) { c.fill(command, 3, ""); c.fill(command, 2, later) }, queueState{ready: 3, delayed: 2}},
		"Claimed":         {func(c finishedClient, command string) { c.fill(command, 3, ""); c.take(command, notInThisTest) }, queueState{ready: 2, inProgress: 1}},
		"Completed":       {back("result", completedBody), queueState{ready: 2}},
		"Failed":          {back("result", failedBody), queueState{ready: 2, dlq: 1}},
		"Nacked":          {back("nack", `{"reason":"boom"}`), queueState{ready: 3}},
		"NackedWithDelay": {back("nack", `{"reason":"boom"`+later+`}`), queueState{ready: 2, delayed: 1}},
		"Abandoned":       {back("abandon", `{}`), queueState{ready: 3}},
		"Deferred":        {back("defer", `{"reason":"no slot"`+later+`}`), queueState{ready: 2, delayed: 1}},
		"DeadLettered":    {func(c finishedClient, command string) { die(c, command) }, queueState{dlq: 1}},
		"Requeued": {func(c finishedClient, command string) {
			c.call(http.StatusOK, http.MethodPost, "/admin/tasks/"+die(c, command)+"/requeue", "", nil)
		}, queueState{ready: 1}},
		"Deleted": {func(c finishedClient, command string) {
			c.call(http.StatusNoContent, http.MethodDelete, "/admin/tasks/"+die(c, command), "", nil)
		}, queueState{}},
		"Purged": {func(c finishedClient, command string) {
			c.fill(command, 3, "")
			c.fill(command, 2, later)
			c.call(http.StatusOK, http.MethodPost, "/admin/queues/"+command+"/purge?state=ready", "", nil)
		}, queueState{delayed: 2}},
		"Paused": {func(c finishedClient, command string) {
			c.fill(command, 3, "")
			c.call(http.StatusOK, http.MethodPost, "/admin/queues/"+command+"/pause", `{}`, nil)
		}, queueState{ready: 3, paused: true}},
		// The claim makes the task ready before it takes it.
		"Promoted": {func(c finishedClient, command string) {
			c.fill(command, 1, `,"delaySeconds":1`)
			c.end(c.take(command, notInThisTest), "abandon", `{}`)
		}, queueState{ready: 1}},
		// The task goes back by itself and is due a little later.
		"LeaseExpired": {func(c finishedClient, command string) {
			c.fill(command, 3, "")
			c.take(command, 1)
		}, queueState{ready: 2, delayed: 1}},
	}
}

// Whatever became of its tasks, a queue has the numbers in the metrics that the admin
// route has, also after a restart. The old gauge went wrong with every task that went
// back to its queue.
func TestTheQueueGaugesSayWhatTheAdminRouteSays(t *testing.T) {
	t.Parallel()
	for _, shards := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			dir := t.TempDir()
			open := func() (finishedClient, *wakeupServer) {
				s := startWakeupServerAt(t, dir, shards, everySecond)
				return newFinishedClient(t, s.url), s
			}
			c, server := open()
			want := map[string]queueState{}
			for name, way := range queueWays() {
				command := fmt.Sprintf("%s-%d", name, shards)
				way.happens(c, command)
				want[command] = way.leaves
			}
			expectGauges(t, "at the end", want, c)
			var listed domain.QueuePage
			c.call(http.StatusOK, http.MethodGet, "/admin/queues", "", &listed)
			listed.Queues = slices.DeleteFunc(listed.Queues, func(q domain.QueueStats) bool { return !q.Paused })
			if len(listed.Queues) != 1 || string(listed.Queues[0].Command) != fmt.Sprintf("paused-%d", shards) {
				t.Errorf("the list of the queues has these paused ones: %+v", listed.Queues)
			}
			server.stop()

			c, _ = open()
			expectGauges(t, "after a restart", want, c)
			paused := fmt.Sprintf("Paused-%d", shards)
			c.call(http.StatusOK, http.MethodPost, "/admin/queues/"+paused+"/resume", "", nil)
			expectGauges(t, "after the resume", map[string]queueState{paused: {ready: 3}}, c)

			all := scrapeAll(t, c)
			for command, state := range want {
				if depth := all[0].Total("codeq_queue_depth", map[string]string{"command": command, "queue": "ready"}); depth != state.ready {
					t.Errorf("%s: codeq_queue_depth is %v while %v tasks are ready", command, depth, state.ready)
				}
			}
		})
	}
}

// everySecond has a server look at its queues as often as it can.
func everySecond(cfg *config.Config) { cfg.Metrics.SampleIntervalSeconds = 1 }

// A queue that nobody works on gets older by the second. The wait of its tasks comes to
// the histogram when somebody takes them, and then nothing is left that waits.
func TestTheAgeOfAQueueRisesAsItBacksUpAndFallsAsItDrains(t *testing.T) {
	t.Parallel()
	const command = "BackedUp"
	c := newFinishedClient(t, startWakeupServerAt(t, t.TempDir(), 2, everySecond).url)
	waits := func(what string) float64 {
		return metric.Process(t).Total("codeq_task_wait_seconds_"+what, map[string]string{"command": command})
	}
	c.fill(command, 4, "")
	age := 0.0
	for range 2 {
		before := age
		wait.Until(t, wait.DefaultTimeout, "the oldest task to get older", func() bool {
			age = scrapeAll(t, c).age(command)
			return age > before
		})
	}
	if n := waits("count"); n != 0 {
		t.Fatalf("%v waits are over before anybody took a task", n)
	}

	for range 4 {
		c.end(c.take(command, notInThisTest), "result", completedBody)
	}
	if n, sum := waits("count"), waits("sum"); n != 4 || sum < age {
		t.Errorf("%v waits took %v seconds together, want 4 of which one took %v", n, sum, age)
	}
	wait.Until(t, wait.DefaultTimeout, "the queue to be empty and without an age", func() bool {
		all := scrapeAll(t, c)
		return all.age(command) == 0 && all.state(command) == queueState{}
	})
}

// Each shard is reported by the node that leads it, and by no other. The sum over the
// nodes is the cluster. A node that has lost the lead says nothing from then on, although
// it still runs and remembers the tasks: they would count twice as soon as another one
// leads.
func TestTheQueueGaugesFollowTheLeaders(t *testing.T) {
	parallelCluster(t)
	const shards, tasks, command, paused = 2, 8, "Led", "Halted"
	cluster := newVersionCluster(t)
	start := func(n *versionNode) {
		cluster.start(n, current, func(cfg *config.Config) { withShards(t, shards)(cfg); everySecond(cfg) })
	}
	for _, n := range slices.Backward(cluster.nodes) { // the node that bootstraps goes last
		start(n)
	}
	cluster.waitVersion(clusterversion.Build().Max)
	old := cluster.leader()
	c := newFinishedClient(t, "").at(old)
	running := func() []finishedClient {
		clients := []finishedClient{c.at(cluster.leader())}
		for _, n := range cluster.running() {
			if n.server.URL+"/v1/codeq" != clients[0].url {
				clients = append(clients, c.at(n))
			}
		}
		return clients
	}

	c.fill(command, tasks, "")
	c.fill(paused, 1, "")
	c.call(http.StatusOK, http.MethodPost, "/admin/queues/"+paused+"/pause", `{}`, nil)
	want := map[string]queueState{command: {ready: tasks}, paused: {ready: 1, paused: true}}
	expectGauges(t, "with three nodes", want, running()...)
	var age float64
	wait.Until(t, wait.DefaultTimeout, "the tasks to wait for a second", func() bool {
		age = scrapeAll(t, running()...).age(command)
		return age >= 1
	})

	for _, n := range cluster.running() {
		if n != old {
			n.stop()
		}
	}
	wait.Until(t, 20*time.Second, "the node that is left to give up the lead", func() bool {
		return !slices.ContainsFunc(old.app.RaftGroups, func(g RaftGroupStatus) bool { return g.IsLeader() })
	})
	alone := scrapeAll(t, c)
	for series := range alone[0] {
		for _, gauge := range queueGaugeNames {
			if strings.HasPrefix(series, gauge+"{") {
				t.Errorf("a node that leads nothing reports %s", series)
			}
		}
	}

	for _, n := range cluster.nodes {
		if n != old {
			start(n)
		}
	}
	// The first sample of a leader has the age: it is in the store and does not begin
	// with the lead.
	wait.Until(t, 20*time.Second, "a leader to look at its queues", func() bool {
		all := scrapeAll(t, running()...)
		since := all.age(command)
		if since > 0 && since < age {
			t.Fatalf("after the election the oldest task waits for %vs, it was %vs before", since, age)
		}
		return since > 0
	})
	expectGauges(t, "after the election", want, running()...)
}
