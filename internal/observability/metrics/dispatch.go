package metrics

import "github.com/prometheus/client_golang/prometheus"

// commandLabel is the command of a queue, spelled as the server first met it.
const commandLabel = "command"

// The dispatch limits (ADR 0021). Only the node that leads a shard dispatches
// its tasks, so the sum over the nodes describes the cluster.
var (
	// QueueInFlight is the number of tasks workers hold, which the cap of a
	// queue or a tenant bounds. A claim counts from the moment it goes for a
	// task.
	QueueInFlight = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "queue_inflight", Help: "Tasks that workers hold, per command, on the node that leads them."}, []string{commandLabel})
	// DispatchThrottledTotal counts the claims that maxDispatchPerSecond turned
	// away, or left with fewer tasks than they asked for. A claim that waits
	// counts each time it looks.
	DispatchThrottledTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: namespace, Name: "dispatch_throttled_total", Help: "Claim attempts that the dispatch rate of a queue turned away or cut short, per command."}, []string{commandLabel})
	// DispatchParked is the number of ready tasks that wait in the line of their
	// concurrency key, as far as the hint bound of ADR 0015 lets the node know
	// them.
	DispatchParked = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "dispatch_parked", Help: "Ready tasks that wait in the line of their concurrency key, per command, on the node that leads them."}, []string{commandLabel})
)

func init() {
	prometheus.MustRegister(QueueInFlight, DispatchThrottledTotal, DispatchParked)
}
