package domain

import "time"

// SubmitResultRequest is what a worker reports when it finishes a task. A
// COMPLETED result can carry Result; a FAILED one carries Error. A CANCELLED one
// ends a task that somebody has asked to cancel, and needs neither.
type SubmitResultRequest struct {
	WorkerID string `json:"workerId,omitempty"`
	// TenantID is the tenant of the caller. The transport sets it from the
	// verified token and it is never read from a request body: a result is
	// accepted only for a task of this tenant, and a task of another tenant
	// answers as an unknown task does.
	TenantID string     `json:"-"`
	Status   TaskStatus `json:"status" binding:"required"`
	// Result has a json.Number for each number that a worker sent, which keeps
	// all its digits.
	Result    map[string]any `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
	Artifacts []ArtifactIn   `json:"artifacts,omitempty"`
}

// ArtifactIn names a file that belongs to a result, by the URL where the worker
// has stored it. The server keeps the two and never reads the file.
type ArtifactIn struct {
	Name string `json:"name" binding:"required"`
	URL  string `json:"url,omitempty"`
}

// ArtifactOut is an artifact as returned to the producer. A result from before
// v1.0.0 can have one with a file:// URL: the server stored files then, each on
// the disk of the node that took the result.
type ArtifactOut struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// ResultRecord is the stored outcome of a task. Its JSON has no result when the
// worker reported none. A record that was read from the store has a json.Number
// for each number in Result.
type ResultRecord struct {
	TaskID      string         `json:"taskId"`
	Status      TaskStatus     `json:"status"`
	Result      map[string]any `json:"result,omitempty"`
	Error       string         `json:"error,omitempty"`
	Artifacts   []ArtifactOut  `json:"artifacts,omitempty"`
	CompletedAt time.Time      `json:"completedAt"`
}
