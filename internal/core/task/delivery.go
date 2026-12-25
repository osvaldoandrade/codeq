package task

import "github.com/osvaldoandrade/codeq/pkg/domain"

// This file holds the rules of delivery accounting (ADR 0016).
//
// The attempts of a task are its deliveries: a claim adds one when it
// commits, and nothing else adds to them. A nack and an expired lease only
// compare them with the limit.

// Limits are the bounds of the server for a task that sets none of its own.
type Limits struct {
	MaxAttempts int
}

// Why a task was dead-lettered, when the worker gave no reason of its own.
// The value is the error of the task.
const (
	ReasonMaxAttempts  = "MAX_ATTEMPTS"
	ReasonLeaseExpired = "LEASE_EXPIRED"
)

// Nack says how a worker gives back a task whose run failed.
type Nack struct {
	// DelaySeconds is how long the task waits before it can be claimed
	// again. Zero means that it can be claimed at once.
	DelaySeconds int
	// Reason is the error of the task if this was its last delivery.
	Reason string
}

// Returned says what became of a task that was given back.
type Returned struct {
	// Task is the task as it is stored now.
	Task *domain.Task
	// DelaySeconds is how long the task waits before it can be claimed again.
	DelaySeconds int
	// DeadLettered reports that this was the last delivery of the task: it
	// has failed and waits in the dead-letter queue.
	DeadLettered bool
}

// AttemptsSpent reports whether t has had its last delivery: one that fails
// now dead-letters it. A task is delivered at least once, whatever its limit
// says.
func AttemptsSpent(t *domain.Task, limits Limits) bool {
	return t.Attempts >= firstPositive(t.MaxAttempts, limits.MaxAttempts, 1)
}

// firstPositive returns the first value above zero, or zero when there is
// none.
func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}
