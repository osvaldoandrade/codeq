package domain

// QueueState names one of the per-queue indexes a task sits in. The values
// match the counters of QueueStats, so a listing and the stats of a queue
// speak the same vocabulary.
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
)

// ErrInvalidQueueState rejects a listing for a state other than the
// QueueState constants.
var ErrInvalidQueueState = ErrInvalidRequest.Withf("invalid 'state' (use ready, delayed, inProgress or dlq)")

// ErrInvalidCursor rejects a listing cursor that a previous page of the same
// (tenant, command, state) listing did not return.
var ErrInvalidCursor = ErrInvalidRequest.Withf("invalid 'cursor'")

// ErrInvalidListLimit rejects a page size outside the bounds the scheduler
// accepts.
var ErrInvalidListLimit = ErrInvalidRequest.Withf("invalid 'limit' (use 1 to 500)")

// ParseQueueState returns the QueueState named s, or ErrInvalidQueueState.
func ParseQueueState(s string) (QueueState, error) {
	switch st := QueueState(s); st {
	case QueueStateReady, QueueStateDelayed, QueueStateInProgress, QueueStateDLQ:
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
