package metrics

import "github.com/prometheus/client_golang/prometheus"

const (
	namespace = "codeq"
	// labelRoute is the bounded route-template label shared by several vectors.
	labelRoute = "route"
)

const shardLabel = "shard"

// topicLabel is the label of the metrics about published messages. Topic gives its
// value.
const topicLabel = "topic"

// labelOutcome is the bounded outcome label shared by the reaper sweep and
// JWKS refresh vectors; each vector documents its fixed value set.
const labelOutcome = "outcome"

const labelReason = "reason"

// stateLabel is the bounded state label shared by several vectors; each vector
// documents its fixed value set.
const stateLabel = "state"

var (
	// AbsoluteIdentityUsage tracks accepted tasks and their no-payload replay metadata.
	AbsoluteIdentityUsage = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "absolute_identity_usage", Help: "Accepted absolute task identities and replay tombstones held per shard."}, []string{shardLabel})
	// AbsoluteIdentityCapacity reports the configured per-shard metadata budget.
	AbsoluteIdentityCapacity = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "absolute_identity_capacity", Help: "Configured absolute identity metadata budget per shard; never increased automatically."}, []string{shardLabel})
	// AbsoluteIdentityRefused counts new identities refused by the bounded budget.
	AbsoluteIdentityRefused = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: namespace, Name: "absolute_identity_refused_total", Help: "New absolute task accepts refused by the per-shard metadata budget."}, []string{shardLabel})
	// AbsoluteExpiredPurged counts physical absolute payload retirement.
	AbsoluteExpiredPurged = prometheus.NewCounter(prometheus.CounterOpts{Namespace: namespace, Name: "absolute_expired_purged_total", Help: "Absolute task payloads retired by bounded cleanup."})
	// ReaperTicks counts reaper sweeps by outcome: idle (nothing due),
	// progress, stalled (due work and none of it finished), error, or deferred
	// until a new leader has applied its log (ADR 0015).
	ReaperTicks = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: namespace, Name: "reaper_ticks_total", Help: "Reaper sweeps by sweep (lease, ttl, retention, idempotency, audit) and outcome (idle, progress, stalled, error, deferred)."}, []string{"sweep", labelOutcome})
	// AbsoluteCompletedPurged counts absolute tasks removed entirely on their
	// acknowledged completion (ADR 0012), or because they were cancelled
	// (ADR 0019).
	AbsoluteCompletedPurged = prometheus.NewCounter(prometheus.CounterOpts{Namespace: namespace, Name: "absolute_completed_purged_total", Help: "Absolute tasks removed entirely on acknowledged completion or cancellation."})
)

var (
	TaskCreatedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "task_created_total",
			Help:      "Total number of tasks created (enqueued).",
		},
		[]string{"command"},
	)

	// TopicPublishedTotal counts the messages published to a topic. A repeat of a
	// message that is stored already does not count.
	TopicPublishedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "topic_published_total",
			Help:      "Total number of messages published to a topic.",
		},
		[]string{topicLabel},
	)

	// TopicFanoutTasksTotal counts the tasks that published messages became. They
	// also count in TaskCreatedTotal, under the queues of the subscriptions.
	TopicFanoutTasksTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "topic_fanout_tasks_total",
			Help:      "Total number of tasks created for the subscriptions of a topic by the messages published to it.",
		},
		[]string{topicLabel},
	)

	TaskClaimedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "task_claimed_total",
			Help:      "Total number of tasks claimed by workers.",
		},
		[]string{"command"},
	)

	// ClaimAttemptsTotal counts how often a claim looked for a task, by
	// outcome: claimed, empty or error. A request that waits looks again each
	// time it is woken, so the empty ones are the cost of idle workers.
	ClaimAttemptsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "claim_attempts_total",
			Help:      "Total number of times a claim looked for a task, labeled by outcome (claimed, empty, error).",
		},
		[]string{labelOutcome},
	)

	// TaskCompletedTotal counts finished tasks. reason is one of the Reason
	// constants of internal/core/task for a FAILED one, and empty for any
	// other.
	TaskCompletedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "task_completed_total",
			Help:      "Total number of tasks completed, labeled by final status and, for a failed one, by the reason it was dead-lettered.",
		},
		[]string{"command", "status", labelReason},
	)

	// DeadLetterRoutesTotal counts what became of the dead letters whose topic
	// names a dead-letter topic: copied to it, or why not.
	DeadLetterRoutesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "dead_letter_routes_total",
			Help:      "Dead letters of queues whose topic names a dead-letter topic, by outcome: copied, or in their own queue only because of no_topic, absolute_expiry or circle.",
		},
		[]string{"command", labelOutcome},
	)

	// TaskDeferredTotal counts deliveries that were given back unused and
	// undone: a defer, an abandon, or a claim the server could not deliver.
	TaskDeferredTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "task_deferred_total",
			Help:      "Total number of deliveries given back unused, which count as a deferral of the task and not as an attempt.",
		},
		[]string{"command"},
	)

	// TaskCancelledTotal counts tasks that ended CANCELLED. phase is one of the
	// Phase constants of internal/core/task: where the cancel found the task. A
	// request to cancel a task in progress counts when the task ends so.
	TaskCancelledTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "task_cancelled_total",
			Help:      "Total number of tasks that ended CANCELLED, labeled by where the cancel found them (waiting, in_progress).",
		},
		[]string{"command", "phase"},
	)

	TaskProcessingLatencySeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "task_processing_latency_seconds",
			Help:      "End-to-end latency from task creation to completion (seconds).",
			Buckets:   []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600},
		},
		[]string{"command", "status"},
	)

	// LeaseExpiredTotal counts leases that ran out, whether the reaper has found
	// them or a claim that came first.
	LeaseExpiredTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "lease_expired_total",
			Help:      "Total number of leases that ran out before the worker answered. The task goes back to its queue or becomes a dead letter.",
		},
		[]string{"command"},
	)

	WebhookDeliveriesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "webhook_deliveries_total",
			Help:      "Total number of webhook deliveries, labeled by kind and outcome.",
		},
		[]string{"kind", "command", "outcome"},
	)

	// QuotaRefusedTotal counts the tasks, schedules, topics and subscriptions that
	// a quota refused. The quota is the name of its setting under limits.
	QuotaRefusedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "quota_refused_total",
			Help:      "Total number of creates refused by a quota, labeled by the setting that holds it.",
		},
		[]string{"quota"},
	)

	RateLimitHitsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "rate_limit_hits_total",
			Help:      "Total number of requests over a rate limit, labeled by scope and operation. A Ready on a worker stream waits for its turn, any other request is refused.",
		},
		[]string{"scope", "operation"},
	)

	// BindingScopeDeniedTotal counts refused binding-scoped token requests
	// (platform ADR-0022). Labels are bounded: reason is a fixed code set and
	// route is a registered route template or a fixed gRPC stream name.
	BindingScopeDeniedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "binding_scope_denied_total",
			Help:      "Total number of refused binding-scoped token requests, labeled by reason and route.",
		},
		[]string{labelReason, labelRoute},
	)

	// LeaderForwardTotal counts follower-to-leader forwarding decisions
	// (platform ADR-0022 C1.5). Labels are bounded: route is a registered
	// route template and result is a fixed set defined by leaderforward.
	LeaderForwardTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "leader_forward_total",
			Help:      "Total number of follower-to-leader request forwards, labeled by route and result.",
		},
		[]string{labelRoute, "result"},
	)

	// LeadershipRoundsTotal counts the times a node asked a majority of a Raft
	// group whether it still leads, before answers that needed no commit
	// (ADR 0028). result is "confirmed" or "refused".
	LeadershipRoundsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "leadership_rounds_total",
			Help:      "Total number of times this node asked a majority of a Raft group whether it still leads, labeled by result.",
		},
		[]string{"result"},
	)

	// LeadershipWaitsTotal counts the answers that waited for such a round.
	// Many answers share one round, so this grows faster than the rounds.
	LeadershipWaitsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "leadership_waits_total",
			Help:      "Total number of answers that waited for a majority to confirm that this node leads.",
		},
	)

	// IdempotencyConflictTotal counts create requests refused with 409
	// idempotency_conflict because the key already maps to a task the caller
	// may not replay (another tenant, or another topic for a binding token).
	// route is a registered route template; kind is "binding" or "token".
	IdempotencyConflictTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "idempotency_conflict_total",
			Help:      "Total number of create requests refused because the idempotency key belongs to another tenant or topic.",
		},
		[]string{labelRoute, "kind"},
	)

	// ScheduleFiresTotal counts recurring schedule slots by outcome:
	// enqueued (task created or replayed and the slot recorded), failed
	// (the slot could not be settled; retried on the next tick), superseded
	// (the spec changed while firing; the next tick follows the new spec),
	// skipped_overlap (the task of the slot before was not finished), missed
	// (nobody fired the slot in time and the catch-up policy gave it up, at
	// most ten for each schedule and outage, or its queue was full) or refused
	// (the server refused its task). manual counts the runs outside the slots.
	ScheduleFiresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "schedule_fires_total",
			Help:      "Total number of recurring schedule slots settled and of manual runs, labeled by outcome.",
		},
		[]string{"outcome"},
	)

	// ScheduleFireDelaySeconds is how late a slot was enqueued relative to
	// its scheduled time.
	ScheduleFireDelaySeconds = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "schedule_fire_delay_seconds",
			Help:      "Delay between a recurring schedule slot and the enqueue of its task.",
			Buckets:   []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 300},
		},
	)
)

func init() {
	prometheus.MustRegister(
		AbsoluteIdentityUsage, AbsoluteIdentityCapacity, AbsoluteIdentityRefused, AbsoluteExpiredPurged, AbsoluteCompletedPurged,
		ReaperTicks,
		TaskCreatedTotal,
		TopicPublishedTotal,
		TopicFanoutTasksTotal,
		TaskClaimedTotal,
		ClaimAttemptsTotal,
		TaskCompletedTotal,
		DeadLetterRoutesTotal,
		TaskDeferredTotal,
		TaskCancelledTotal,
		TaskProcessingLatencySeconds,
		LeaseExpiredTotal,
		WebhookDeliveriesTotal,
		QuotaRefusedTotal,
		RateLimitHitsTotal,
		BindingScopeDeniedTotal,
		LeaderForwardTotal,
		LeadershipRoundsTotal,
		LeadershipWaitsTotal,
		IdempotencyConflictTotal,
		ScheduleFiresTotal,
		ScheduleFireDelaySeconds,
	)
}
