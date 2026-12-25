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
)

func init() {
	prometheus.MustRegister(QueueInFlight)
}
