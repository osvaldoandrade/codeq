package domain

import "time"

// ErrInvalidRequeueLimit rejects a bulk requeue limit outside the bounds the
// scheduler accepts.
var ErrInvalidRequeueLimit = ErrInvalidRequest.Withf("invalid 'limit' (use 1 to 1000)")

// ErrCleanupBeforeInFuture rejects an administrative cleanup whose cutoff is
// later than now: retention ends by the clock, not by request.
var ErrCleanupBeforeInFuture = ErrInvalidRequest.Withf("invalid 'before' (must not be in the future)")

// DLQRequeue is the outcome of one bulk requeue of a dead-letter queue.
// Requeued counts the tasks moved back to the ready queue by this call.
// Remaining reports that the dead-letter queue still holds entries, so a
// caller drains it by repeating the call until Remaining is false.
type DLQRequeue struct {
	Requeued  int  `json:"requeued"`
	Remaining bool `json:"remaining"`
}

// DeadLetter is the origin of a task that the server added to a dead-letter
// topic because a task of another queue was dead-lettered. That task is still
// in its own queue, until it is requeued, deleted or its retention ends.
type DeadLetter struct {
	SourceCommand Command `json:"sourceCommand"`
	TaskID        string  `json:"taskId"`
	// Attempts is how often the other task was delivered.
	Attempts int `json:"attempts"`
	// Error is why it failed.
	Error    string    `json:"error,omitempty"`
	FailedAt time.Time `json:"failedAt"`
	// Path is there when the other task was such a copy itself: the queues the
	// payload was in before SourceCommand, the first one first.
	Path []Command `json:"path,omitempty"`
}
