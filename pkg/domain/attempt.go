package domain

import "time"

// AttemptOutcome says how an attempt at a task ended.
type AttemptOutcome string

// The ways an attempt ends. Clients read them in the attempt log of a task, so
// their spelling is part of the API.
const (
	// AttemptCompleted: the worker submitted a result with the status COMPLETED.
	AttemptCompleted AttemptOutcome = "completed"
	// AttemptFailed: the worker submitted a result with the status FAILED.
	AttemptFailed AttemptOutcome = "failed"
	// AttemptNacked: the worker gave the task back because its run failed.
	AttemptNacked AttemptOutcome = "nack"
	// AttemptDeferred: the worker gave the task back without running it, or
	// the server took it back because the claim never reached the worker.
	AttemptDeferred AttemptOutcome = "deferred"
	// AttemptAbandoned: the worker gave up the task, as it does when it shuts
	// down.
	AttemptAbandoned AttemptOutcome = "abandoned"
	// AttemptLeaseExpired: the lease of the worker ran out.
	AttemptLeaseExpired AttemptOutcome = "lease_expired"
	// AttemptCancelled: somebody withdrew the task while the worker held it.
	AttemptCancelled AttemptOutcome = "cancelled"
)

// Attempt is a delivery of a task that has ended: who held the task, for how
// long, and how it ended.
type Attempt struct {
	// N is the number of the delivery: what the attempts of the task were
	// while the worker held it. A delivery that was given back unused does not
	// count, so the next one has the same number, and a requeue from the
	// dead-letter queue starts again at 1.
	N        int    `json:"n"`
	WorkerID string `json:"workerId,omitempty"`
	// ClaimedAt is absent when the task was claimed before the cluster kept
	// attempt logs.
	ClaimedAt *time.Time     `json:"claimedAt,omitempty"`
	EndedAt   time.Time      `json:"endedAt"`
	Outcome   AttemptOutcome `json:"outcome"`
	// Error is what the worker said, or why the server ended the attempt. A
	// long text is cut.
	Error string `json:"error,omitempty"`
}
