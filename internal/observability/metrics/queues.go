package metrics

import (
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Queue is the state of one queue, a queue being one (command, tenant). Several of
// the same queue, such as its parts in different shards, add up.
type Queue struct {
	// Command is the value of the command label, as Command or CommandOf returns it.
	Command string
	Tenant  string

	Ready       int64
	Delayed     int64
	InProgress  int64
	DeadLetters int64
	// OldestReady is how long the task that waits longest has been ready. It is zero
	// when none is, and when the queue is paused.
	OldestReady time.Duration
	Paused      bool
}

func (q *Queue) add(part Queue) {
	q.Ready += part.Ready
	q.Delayed += part.Delayed
	q.InProgress += part.InProgress
	q.DeadLetters += part.DeadLetters
	q.OldestReady = max(q.OldestReady, part.OldestReady)
	q.Paused = q.Paused || part.Paused
}

const tenantLabel = "tenant"

// queueRow names the series of the queues that count together. The tenant is empty
// unless the metrics have a label for it.
type queueRow struct{ command, tenant string }

// queueCollector serves the gauges of the queues.
type queueCollector struct {
	queues    func() (queues []Queue, leads bool)
	perTenant bool
	maxRows   int

	tasks, oldestReady, paused, depth *prometheus.Desc

	// places are the rows with a tenant that have series of their own. An empty
	// queue keeps its place while there is room, so its graph goes down to zero and
	// does not end.
	mu     sync.Mutex
	places map[queueRow]struct{}
}

// NewQueueCollector returns the collector of the queue gauges of one node. queues
// lists the queues of the shards that the node leads at this moment. It returns false
// when there is no such shard: then the node has no series at all, because the leader
// has them. It is called on every scrape, so it must not wait for the disk.
//
// With perTenant every queue has series of its own, with its tenant as a label.
// maxRows bounds them: the queues beyond it count together, for each command, under
// the tenant Other.
func NewQueueCollector(queues func() (queues []Queue, leads bool), perTenant bool, maxRows int) prometheus.Collector {
	labels := []string{commandLabel}
	if perTenant {
		labels = append(labels, tenantLabel)
	}
	desc := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(namespace, "queue", name), help, labels, nil)
	}
	return &queueCollector{
		queues: queues, perTenant: perTenant, maxRows: maxRows, places: map[queueRow]struct{}{},
		tasks:       desc("tasks", "Tasks in a queue by state (ready, delayed, in_progress, dlq), as the store has them. A node reports the shards that it leads, so the sum over the nodes describes the cluster.", append([]string{"state"}, labels...)...),
		oldestReady: desc("oldest_ready_age_seconds", "How long the task that waits longest has been ready, 0 when none is and while the queue is paused. A node reports the shards that it leads, so the highest value of the nodes describes the cluster.", labels...),
		paused:      desc("paused", "1 for a queue that is paused, absent for any other. Only the leader of the first shard reports it.", labels...),
		depth:       desc("depth", `Deprecated, and removed in a later release: use codeq_queue_tasks{state="ready"}, which has the same numbers.`, "queue", commandLabel),
	}
}

// Describe sends the descriptors of the queue gauges.
func (c *queueCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{c.tasks, c.oldestReady, c.paused, c.depth} {
		ch <- desc
	}
}

// Collect sends what is known of every queue.
func (c *queueCollector) Collect(ch chan<- prometheus.Metric) {
	queues, leads := c.queues()
	if !leads {
		return
	}
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	depth := map[string]int64{}
	for row, q := range c.rows(queues) {
		labels := []string{row.command}
		if c.perTenant {
			labels = append(labels, row.tenant)
		}
		for state, n := range map[string]int64{"ready": q.Ready, "delayed": q.Delayed, "in_progress": q.InProgress, "dlq": q.DeadLetters} {
			gauge(c.tasks, float64(n), append([]string{state}, labels...)...)
		}
		gauge(c.oldestReady, q.OldestReady.Seconds(), labels...)
		if q.Paused {
			gauge(c.paused, 1, labels...)
		}
		depth[row.command] += q.Ready
	}
	for command, ready := range depth {
		gauge(c.depth, float64(ready), "ready", command)
	}
}

// rows adds up the queues that count together. An empty queue that has series has a
// row of zeros.
func (c *queueCollector) rows(queues []Queue) map[queueRow]*Queue {
	c.mu.Lock()
	defer c.mu.Unlock()
	rows := map[queueRow]*Queue{}
	for row := range c.placesFor(queues) {
		rows[row] = &Queue{}
	}
	for _, q := range queues {
		row := c.rowOf(q)
		if rows[row] == nil {
			row = c.fold(row)
		}
		if rows[row] == nil {
			rows[row] = &Queue{}
		}
		rows[row].add(q)
	}
	return rows
}

func (c *queueCollector) rowOf(q Queue) queueRow {
	row := queueRow{command: validLabel(q.Command)}
	if c.perTenant {
		row.tenant = validLabel(q.Tenant)
	}
	return row
}

// placesFor returns the rows that queues can have of their own, and those that empty
// queues had before.
func (c *queueCollector) placesFor(queues []Queue) map[queueRow]struct{} {
	if !c.perTenant {
		// These are the commands with a place of their own in all other metrics.
		clear(c.places)
		for _, command := range commands.all() {
			c.places[queueRow{command: command}] = struct{}{}
		}
	}
	all := maps.Clone(c.places)
	inUse := map[queueRow]struct{}{}
	for _, q := range queues {
		all[c.rowOf(q)], inUse[c.rowOf(q)] = struct{}{}, struct{}{}
	}
	if c.perTenant && len(all) > c.maxRows {
		maps.DeleteFunc(c.places, func(row queueRow, _ struct{}) bool {
			_, needed := inUse[row]
			return !needed
		})
	}
	for row := range inUse {
		if len(c.places) < c.maxRows {
			c.places[row] = struct{}{}
		}
	}
	return c.places
}

// fold returns the row of the queues that found no place.
func (c *queueCollector) fold(row queueRow) queueRow {
	if !c.perTenant {
		return queueRow{command: Other}
	}
	tenantsFolded.Inc()
	if _, bounded := commands.labelOf(strings.ToLower(row.command)); !bounded {
		row.command = Other
	}
	return queueRow{command: row.command, tenant: Other}
}

var tenantsFolded = FoldedTotal.WithLabelValues(tenantLabel)
