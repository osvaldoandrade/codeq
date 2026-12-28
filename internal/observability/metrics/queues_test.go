package metrics

import (
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// nodeQueues is what a test says about the queues of a node.
type nodeQueues struct {
	queues []Queue
	leads  bool
}

func queueRegistry(perTenant bool, maxRows int) (*nodeQueues, *prometheus.Registry) {
	node := &nodeQueues{leads: true}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(NewQueueCollector(func() ([]Queue, bool) { return node.queues, node.leads }, perTenant, maxRows))
	return node, registry
}

// queueGauges gathers the gauges of the commands that begin with prefix. The other
// tests of the process have commands too.
func queueGauges(t *testing.T, registry *prometheus.Registry, prefix string) map[string]float64 {
	t.Helper()
	got := map[string]float64{}
	for series, value := range gauges(t, registry) {
		name, labels, _ := strings.Cut(strings.TrimPrefix(series, "codeq_queue_"), " ")
		if strings.HasPrefix(labels, prefix) {
			got[name+" "+labels] = value
		}
	}
	return got
}

func expectGauges(t *testing.T, when string, got, want map[string]float64) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("%s:\n got %v\nwant %v", when, got, want)
	}
}

// states are the gauges of a queue whose labels are given.
func states(labels, tenant string, ready, delayed, inProgress, dlq, age float64) map[string]float64 {
	tasks := func(state string) string { return strings.TrimSuffix("tasks "+labels+" "+state+" "+tenant, " ") }
	return map[string]float64{
		tasks("ready"): ready, tasks("delayed"): delayed, tasks("in_progress"): inProgress, tasks("dlq"): dlq,
		strings.TrimSuffix("oldest_ready_age_seconds "+labels+" "+tenant, " "): age,
	}
}

func together(sets ...map[string]float64) map[string]float64 {
	all := map[string]float64{}
	for _, set := range sets {
		maps.Copy(all, set)
	}
	return all
}

// The parts of a queue in several shards and the queues of several tenants add up,
// and the task that waits longest gives the age.
func TestQueueGaugesAddUp(t *testing.T) {
	t.Parallel()
	node, registry := queueRegistry(false, 100)
	idle := Command("add-up-idle")
	node.queues = []Queue{
		{Command: "add-up-busy", Tenant: "a", Ready: 3, Delayed: 1, InProgress: 2, DeadLetters: 5, OldestReady: 90 * time.Second},
		{Command: "add-up-busy", Tenant: "b", Ready: 5, Paused: true},
		{Command: "add-up-busy", Tenant: "a", Ready: 4, OldestReady: 7 * time.Second},
	}
	busy := together(states("add-up-busy", "", 12, 1, 2, 5, 90), map[string]float64{"depth add-up-busy ready": 12, "paused add-up-busy": 1})
	quiet := together(states(idle, "", 0, 0, 0, 0, 0), map[string]float64{"depth add-up-idle ready": 0})
	expectGauges(t, "with one label", queueGauges(t, registry, "add-up-"), together(busy, quiet))

	// The leader reports a shard, and nobody else.
	node.queues, node.leads = nil, false
	expectGauges(t, "on a node that leads no shard", queueGauges(t, registry, ""), map[string]float64{})
	node.leads = true
	Command("add-up-busy")
	expectGauges(t, "when the queue is empty", queueGauges(t, registry, "add-up-"),
		together(quiet, states("add-up-busy", "", 0, 0, 0, 0, 0), map[string]float64{"depth add-up-busy ready": 0}))
}

func TestQueueGaugesWithTheTenant(t *testing.T) {
	t.Parallel()
	node, registry := queueRegistry(true, 100)
	const cmd = "per-tenant"
	node.queues = []Queue{
		{Command: cmd, Tenant: "a", Ready: 3, OldestReady: time.Second},
		{Command: cmd, Tenant: "a", Ready: 4},
		{Command: cmd, Tenant: "b\xff", DeadLetters: 1, Paused: true},
		{Command: cmd, Ready: 1},
	}
	got := queueGauges(t, registry, cmd)
	want := together(states(cmd, "a", 7, 0, 0, 0, 1), states(cmd, "b\uFFFD", 0, 0, 0, 1, 0),
		map[string]float64{"paused per-tenant b\uFFFD": 1, "depth per-tenant ready": 8})
	for name, value := range states(cmd, "", 1, 0, 0, 0, 0) {
		want[name+" "] = value // the tenant is empty
	}
	expectGauges(t, "three tenants", got, want)
}

// rowsOf returns how many tasks the gauges have in the rows of a command, by tenant.
func rowsOf(t *testing.T, registry *prometheus.Registry, command string) map[string]float64 {
	t.Helper()
	rows := map[string]float64{}
	for series, value := range queueGauges(t, registry, command+" ready") {
		if tenant, isTasks := strings.CutPrefix(series, "tasks "+command+" ready "); isTasks {
			rows[tenant] = value
		}
	}
	return rows
}

// Tenants come from tokens, and there can be any number of them. Those with series
// keep them while they have tasks, and the rest counts together. An empty queue
// makes room when somebody needs it.
func TestTheRowsOfTenantsAreBounded(t *testing.T) {
	const cmd = "bounded-tenants"
	node, registry := queueRegistry(true, 3)
	Command(cmd)
	fill := func(tenants ...string) {
		node.queues = nil
		for _, tenant := range tenants {
			node.queues = append(node.queues, Queue{Command: cmd, Tenant: tenant, Ready: 1})
		}
	}
	for _, step := range []struct {
		name    string
		tenants []string
		want    map[string]float64
		folded  float64
	}{
		{"room for all", []string{"a", "b"}, map[string]float64{"a": 1, "b": 1}, 0},
		{"one is empty", []string{"b"}, map[string]float64{"a": 0, "b": 1}, 0},
		{"the last place", []string{"b", "c"}, map[string]float64{"a": 0, "b": 1, "c": 1}, 0},
		{"the place of an empty one", []string{"b", "c", "d"}, map[string]float64{"b": 1, "c": 1, "d": 1}, 0},
		{"two too many", []string{"e", "d", "c", "f", "b"}, map[string]float64{"b": 1, "c": 1, "d": 1, Other: 2}, 2},
		{"room again", []string{"e", "f"}, map[string]float64{"e": 1, "f": 1}, 0},
	} {
		fill(step.tenants...)
		before := folded(t, tenantLabel)
		expectGauges(t, step.name, rowsOf(t, registry, cmd), step.want)
		if got := folded(t, tenantLabel) - before; got != step.folded {
			t.Errorf("%s: %v queues were folded, want %v", step.name, got, step.folded)
		}
	}
}

// A paused queue can have a command that no metric has met, and there may be many of
// them. They cannot get past the bound either.
func TestTheRowsOfUnknownCommandsAreBounded(t *testing.T) {
	t.Parallel()
	const maxRows, many = 5, 50
	for _, perTenant := range []bool{false, true} {
		node, registry := queueRegistry(perTenant, maxRows)
		for i := range many {
			node.queues = append(node.queues, Queue{Command: "nobody-uses-" + strconv.Itoa(i), Tenant: strconv.Itoa(i), Paused: true})
		}
		var rows, rest int
		for series := range gauges(t, registry) {
			if strings.HasPrefix(series, "codeq_queue_paused") {
				rows++
				if strings.Contains(series, Other) {
					rest++
				}
			}
		}
		// The commands of the other tests may have taken all of the places.
		if rows > maxRows+1 || rest != 1 {
			t.Errorf("per tenant %v: %d rows for %d paused queues, %d of them for the rest", perTenant, rows, many, rest)
		}
	}
}

// Two servers may scrape at once.
func TestQueueGaugesUnderConcurrentScrapes(t *testing.T) {
	t.Parallel()
	node, registry := queueRegistry(true, 10)
	for i := range 50 {
		node.queues = append(node.queues, Queue{Command: "at-once", Tenant: fmt.Sprint("t", i), Ready: 1})
	}
	Command(domain.Command("at-once"))
	var scrapes sync.WaitGroup
	for range 4 {
		scrapes.Go(func() {
			for range 20 {
				var total float64
				for _, ready := range rowsOf(t, registry, "at-once") {
					total += ready
				}
				if total != 50 {
					t.Errorf("%v of 50 tasks are in the metrics", total)
				}
			}
		})
	}
	scrapes.Wait()
}
