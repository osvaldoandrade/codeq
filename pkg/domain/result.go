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

// ArtifactIn is a file a worker attaches to a result, either inline
// (ContentBase64) or by reference (URL).
type ArtifactIn struct {
	// Name of an inline artifact is a path that stays with the result, such as
	// log.txt or logs/out.txt.
	Name          string `json:"name" binding:"required"`
	URL           string `json:"url,omitempty"`
	ContentBase64 string `json:"contentBase64,omitempty"`
	ContentType   string `json:"contentType,omitempty"`
}

// ArtifactOut is a stored artifact as returned to the producer.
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
