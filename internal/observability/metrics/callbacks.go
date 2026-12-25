package metrics

import "github.com/prometheus/client_golang/prometheus"

// The states of a callback in the outbox (Callbacks).
const (
	CallbacksPending = "pending"
	CallbacksFailed  = "failed"
)

// The callbacks that the server owes (ADR 0026). The node that leads a shard
// delivers them and reports the gauges of that shard; the others have no series.
var (
	// CallbackAttempts counts the attempts to deliver a callback by outcome:
	// delivered, rejected (the receiver answered, but not with a 2xx status),
	// unanswered, or refused (the outbound policy does not allow the
	// destination). WebhookDeliveriesTotal counts what came of a callback in the
	// end.
	CallbackAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: namespace, Name: "callback_attempts_total", Help: "Attempts to deliver a task callback, by outcome (delivered, rejected, unanswered, refused)."}, []string{labelOutcome})
	// Callbacks is how many callbacks a shard keeps, by state.
	Callbacks = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "callbacks", Help: "Task callbacks kept per shard, by state: pending ones wait for an attempt, failed ones were given up and stay as long as their task. Only the leader of the shard reports them."}, []string{shardLabel, stateLabel})
	// CallbackOldestPendingAgeSeconds is how long ago the event occurred that has
	// waited the longest, and 0 when none waits.
	CallbackOldestPendingAgeSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "callback_oldest_pending_age_seconds", Help: "Age of the oldest task callback that waits to be delivered, per shard; 0 when none waits. Only the leader of the shard reports it."}, []string{shardLabel})
)

func init() {
	prometheus.MustRegister(CallbackAttempts, Callbacks, CallbackOldestPendingAgeSeconds)
}
