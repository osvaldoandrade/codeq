package metrics

import "github.com/prometheus/client_golang/prometheus"

// deliveryBuckets spread from a queue whose workers wait for tasks to one that
// stands still for hours, and from a task that only writes a row to one that
// runs for as long as the longest lease.
var deliveryBuckets = []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60, 300, 900, 3600, 14400, 43200}

// The two parts of a delivery. A task that is delivered again counts again in
// both.
var (
	// TaskWaitSeconds has one observation for each claimed task: how long it
	// was ready before. It starts anew when a task comes back, and a delay
	// that somebody asked for is over before it starts.
	TaskWaitSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace, Name: "task_wait_seconds", Buckets: deliveryBuckets,
		Help: "How long a task was ready before a worker claimed it, for each delivery. A requested delay does not count, nor does an earlier delivery.",
	}, []string{commandLabel})
	// TaskRunSeconds has one observation for each delivery that its worker
	// ended with a result or a nack.
	TaskRunSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace, Name: "task_run_seconds", Buckets: deliveryBuckets,
		Help: "Time from the claim of a task to the result or the nack of its worker. A delivery that ended in any other way does not count, such as one whose lease ran out.",
	}, []string{commandLabel})
)

func init() {
	prometheus.MustRegister(TaskWaitSeconds, TaskRunSeconds)
}
