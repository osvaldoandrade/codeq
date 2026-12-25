package domain

// QueueStats counts the tasks of one command by where they wait, and says
// whether the queue is paused.
type QueueStats struct {
	Command    Command `json:"command"`
	Ready      int64   `json:"ready"`
	Delayed    int64   `json:"delayed"`
	InProgress int64   `json:"inProgress"`
	DLQ        int64   `json:"dlq"`

	QueuePause
}
