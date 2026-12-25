package domain

// QueueState names the tasks of a queue that a listing shows. The first four
// are the indexes a task sits in; their values match the counters of
// QueueStats, so a listing and the stats of a queue speak the same vocabulary.
// The others are the ways a task ends.
type QueueState string

const (
	// QueueStateReady lists PENDING tasks claimable now, in claim order
	// (highest priority first, FIFO within a priority).
	QueueStateReady QueueState = "ready"
	// QueueStateDelayed lists PENDING tasks waiting for their visible time,
	// earliest first.
	QueueStateDelayed QueueState = "delayed"
	// QueueStateInProgress lists IN_PROGRESS tasks held by a worker lease.
	QueueStateInProgress QueueState = "inProgress"
	// QueueStateDLQ lists the dead-lettered tasks: every FAILED one, whether
	// its attempts ran out or its worker failed it.
	QueueStateDLQ QueueState = "dlq"
	// QueueStateCompleted lists the COMPLETED tasks that are still kept, the
	// ones that ended last first.
	QueueStateCompleted QueueState = "completed"
	// QueueStateFailed lists the FAILED tasks in the same way. Every one of
	// them is dead-lettered, so it shows the tasks of QueueStateDLQ in another
	// order.
	QueueStateFailed QueueState = "failed"
	// QueueStateCancelled lists the tasks that ended with StatusCancelled in
	// the same way.
	QueueStateCancelled QueueState = "cancelled"
)

// FinishedStatus returns the status of the tasks that a listing of finished
// tasks shows, and false for a state that names an index a task sits in.
func (s QueueState) FinishedStatus() (TaskStatus, bool) {
	switch s {
	case QueueStateCompleted:
		return StatusCompleted, true
	case QueueStateFailed:
		return StatusFailed, true
	case QueueStateCancelled:
		return StatusCancelled, true
	default:
		return "", false
	}
}

// ErrInvalidQueueState rejects a listing for a state other than the
// QueueState constants.
var ErrInvalidQueueState = ErrInvalidRequest.Withf("invalid 'state' (use %s, %s, %s, %s, %s, %s or %s)", QueueStateReady, QueueStateDelayed,
	QueueStateInProgress, QueueStateDLQ, QueueStateCompleted, QueueStateFailed, QueueStateCancelled)

// ErrInvalidCursor rejects a listing cursor that a previous page of the same
// (tenant, command, state) listing did not return.
var ErrInvalidCursor = ErrInvalidRequest.Withf("invalid 'cursor'")

// ErrInvalidListLimit rejects a page size outside the bounds the scheduler
// accepts.
var ErrInvalidListLimit = ErrInvalidRequest.Withf("invalid 'limit' (use 1 to 500)")

// ParseQueueState returns the QueueState named s, or ErrInvalidQueueState.
func ParseQueueState(s string) (QueueState, error) {
	switch st := QueueState(s); st {
	case QueueStateReady, QueueStateDelayed, QueueStateInProgress, QueueStateDLQ,
		QueueStateCompleted, QueueStateFailed, QueueStateCancelled:
		return st, nil
	default:
		return "", ErrInvalidQueueState
	}
}

// TaskPage is one page of a task listing. NextCursor is empty on the last
// page; otherwise passing it back returns the next page.
type TaskPage struct {
	Tasks      []*Task `json:"tasks"`
	NextCursor string  `json:"nextCursor,omitempty"`
}
