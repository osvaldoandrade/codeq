// Package callback holds the rules of result callbacks (ADR 0026): which event
// the end of a task is, what the event says, and when its delivery is tried
// again or given up.
//
// The producer of a task with a webhook hears of its end through one event. The
// commit that ends the task makes the event, and every attempt to deliver it
// sends the same bytes under the same ID. Only an absolute deadline changes them:
// once that has passed, the event has no content any more (Event.WithoutContent).
package callback

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Type says what happened to a task.
type Type string

// The events of a task. A task ends once, so it has one of them. A task that is
// requeued from the dead-letter queue starts again and has another one when it
// ends again.
const (
	// TaskCompleted: its worker submitted a result with the status COMPLETED.
	TaskCompleted Type = "task.completed"
	// TaskFailed: its worker said that it has failed for good, with a result
	// or with a nack that wants no retry.
	TaskFailed Type = "task.failed"
	// TaskDeadLettered: its last delivery came to nothing.
	TaskDeadLettered Type = "task.dead_lettered"
	// TaskCancelled: somebody withdrew it (ADR 0019).
	TaskCancelled Type = "task.cancelled"
	// TaskExpired: its absolute deadline passed before it ended (ADR 0010).
	TaskExpired Type = "task.expired"
)

// StatusExpired is the status of a task in the event TaskExpired. No stored task
// has it: the task goes when its deadline passes.
const StatusExpired domain.TaskStatus = "EXPIRED"

// failures are the events of a task that ends FAILED, by the reason of
// internal/core/task. Either its worker has decided that, or the server has given
// up on it.
var failures = map[string]Type{
	task.ReasonFailedResult: TaskFailed,
	task.ReasonNotRetryable: TaskFailed,
	task.ReasonMaxAttempts:  TaskDeadLettered,
	task.ReasonLeaseExpired: TaskDeadLettered,
	task.ReasonMaxDeferrals: TaskDeadLettered,
}

// TypeOf names the event of a task that ended with status. reason is, for a task
// that failed, one of the reasons of internal/core/task.
func TypeOf(status domain.TaskStatus, reason string) Type {
	switch status {
	case domain.StatusCompleted:
		return TaskCompleted
	case domain.StatusCancelled:
		return TaskCancelled
	case StatusExpired:
		return TaskExpired
	default:
	}
	if event, decided := failures[reason]; decided {
		return event
	}
	return TaskDeadLettered
}

// Event is the body of a callback.
type Event struct {
	ID   string `json:"id"`
	Type Type   `json:"type"`
	// OccurredAt is when the task ended.
	OccurredAt time.Time `json:"occurredAt"`
	TenantID   string    `json:"tenantId"`
	Task       Subject   `json:"task"`
	// Result, Error and Artifacts are what the task ended with. Without a
	// payload Result is null. Artifacts is a list, also when there are none.
	Result    map[string]any       `json:"result"`
	Error     string               `json:"error"`
	Artifacts []domain.ArtifactOut `json:"artifacts"`
	// ContentExpired says that the absolute deadline of the task has passed
	// (WithoutContent).
	ContentExpired bool `json:"contentExpired,omitempty"`
	Outcome
}

// Subject is the task of an event, as it was when it ended.
type Subject struct {
	ID        string            `json:"id"`
	Command   domain.Command    `json:"command"`
	Status    domain.TaskStatus `json:"status"`
	Attempts  int               `json:"attempts"`
	Deferrals int               `json:"deferrals"`
	Metadata  map[string]string `json:"metadata"`
}

// Outcome is what is left of the body that callbacks had before they were
// events. A receiver written for it finds these fields where they were, and the
// result, the error and the artifacts of the event too. The release after the
// one that introduced events drops them (ADR 0026). None of them is ever empty.
// They are optional because the document of the API must not promise them to a
// receiver that is written today.
type Outcome struct {
	TaskID      string            `json:"taskId,omitempty"`
	EventType   domain.Command    `json:"eventType,omitempty"`
	Status      domain.TaskStatus `json:"status,omitempty"`
	CompletedAt time.Time         `json:"completedAt,omitzero"`
}

// NewEvent describes how t has ended. id is what EventID said before it did, t is
// the task from now on, and reason is as in TypeOf. result is nil for a task that
// ended without one.
func NewEvent(id string, t *domain.Task, reason string, result *domain.ResultRecord, at time.Time) Event {
	event := Event{
		ID:         id,
		Type:       TypeOf(t.Status, reason),
		OccurredAt: at.UTC(),
		TenantID:   t.TenantID,
		Task: Subject{
			ID: t.ID, Command: t.Command, Status: t.Status,
			Attempts: t.Attempts, Deferrals: t.Deferrals, Metadata: map[string]string{},
		},
		Error:     t.Error,
		Artifacts: []domain.ArtifactOut{},
		Outcome:   Outcome{TaskID: t.ID, EventType: t.Command, Status: t.Status, CompletedAt: at},
	}
	maps.Copy(event.Task.Metadata, t.Metadata)
	if result != nil {
		event.Result, event.Error, event.CompletedAt = result.Result, result.Error, result.CompletedAt
		event.Artifacts = append(event.Artifacts, result.Artifacts...)
	}
	return event
}

// WithoutContent returns the event without what the producer and the worker have
// put into the task: its metadata, its result, its error and its artifacts. None of
// that may be told, or kept, after the absolute deadline of the task (ADR 0010). What
// is left says which task it is and how it has ended.
func (e Event) WithoutContent() Event {
	e.Task.Metadata = map[string]string{}
	e.Result, e.Error, e.Artifacts = nil, "", []domain.ArtifactOut{}
	e.ContentExpired = true
	return e
}

// Body is the event as it is sent. Equal events have equal bodies.
func (e Event) Body() ([]byte, error) {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return nil, fmt.Errorf("encode event: %w", err)
	}
	return bytes.TrimSuffix(body.Bytes(), []byte("\n")), nil
}

const (
	eventPrefix = "evt-"
	// runBytes is how much of the hash an ID has. It only has to tell the ends
	// of one task apart, because the rest of the ID is the ID of the task.
	runBytes = 8
)

// EventID returns the ID of the event with which t is about to end. Call it
// before anything about t changes.
//
// The ID is made of the task and of the delivery that ends with it, and of
// nothing that differs when the server ends the task again after a commit with
// an unknown outcome. If both commits take effect, the producer gets one event
// twice and not two events. A task that is requeued from the dead-letter queue
// ends in another delivery, and so with another ID. One that ends while it waits
// is not requeued, so its wait needs no name of its own.
func EventID(t *domain.Task) string {
	began := t.CreatedAt
	if t.Status == domain.StatusInProgress {
		began = t.UpdatedAt // claimed by a release that did not record when
		if t.ClaimedAt != nil {
			began = *t.ClaimedAt
		}
	}
	run := sha256.Sum256(fmt.Appendf(nil, "%d/%d/%d/%d", t.CreatedAt.UnixNano(), began.UnixNano(), t.Attempts, t.Deferrals))
	return eventPrefix + hex.EncodeToString(run[:runBytes]) + "-" + t.ID
}

// TaskOf returns the ID of the task whose end the event with this ID tells, and
// false for a text that is no such ID.
func TaskOf(eventID string) (string, bool) {
	rest, found := strings.CutPrefix(eventID, eventPrefix)
	const run = 2 * runBytes
	if !found || len(rest) <= run || rest[run] != '-' {
		return "", false
	}
	if _, err := hex.DecodeString(rest[:run]); err != nil {
		return "", false
	}
	taskID := rest[run+1:]
	return taskID, domain.ValidTaskID(taskID)
}
