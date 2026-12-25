package domain

// QueueStats counts the tasks of one command by where they wait, and says what
// keeps the workers from getting more of them.
type QueueStats struct {
	Command    Command `json:"command"`
	Ready      int64   `json:"ready"`
	Delayed    int64   `json:"delayed"`
	InProgress int64   `json:"inProgress"`
	DLQ        int64   `json:"dlq"`

	QueuePause
	// DispatchStats is nil on a node that leads no shard. It has a copy of the
	// tasks, but only the leader knows what it does with them.
	*DispatchStats
}

// DispatchStats is how the leader delivers the tasks of a queue right now. A
// limit that is not set is left out.
type DispatchStats struct {
	// InFlight is the number of tasks workers hold and MaxInFlight the most
	// they may, the maxConsumers of the topic.
	InFlight    int `json:"inFlight"`
	MaxInFlight int `json:"maxInFlight,omitempty"`
	// TenantInFlight and TenantMaxInFlight are the same over all queues of the
	// tenant, with limits.tenantMaxInFlight as the most.
	TenantInFlight    *int `json:"tenantInFlight,omitempty"`
	TenantMaxInFlight int  `json:"tenantMaxInFlight,omitempty"`
	// MaxDispatchPerSecond is the rate at which tasks are delivered in the long
	// run. Throttled says that tasks are ready and the next one waits for it.
	MaxDispatchPerSecond float64 `json:"maxDispatchPerSecond,omitempty"`
	Throttled            bool    `json:"throttled,omitempty"`
	// Parked is the number of ready tasks that wait in the line of their
	// concurrencyKey, as far as the leader has them in memory. Held is the number
	// of delayed tasks that hold their key, because the queue is ordered.
	Parked int `json:"parked,omitempty"`
	Held   int `json:"held,omitempty"`
}
