package queuetopic

import (
	"fmt"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Every error of this package unwraps to the domain.Error a client gets for
// it: its code, with the text of the error as the message.

// ValidationError reports a field-level contract violation.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("invalid %s: %s", e.Field, e.Message)
}

// Unwrap gives the error the code domain.ErrValidationFailed.
func (e *ValidationError) Unwrap() error { return domain.ErrValidationFailed.Withf("%s", e.Error()) }

// InvalidField names the refused field in the answer.
func (e *ValidationError) InvalidField() string { return e.Field }

// NotFoundError reports that a tenant-scoped topic does not exist.
type NotFoundError struct {
	TopicID string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("queue topic %q not found", e.TopicID)
}

// Unwrap gives the error the code domain.ErrNotFound.
func (e *NotFoundError) Unwrap() error { return domain.ErrNotFound.Withf("%s", e.Error()) }

// ConflictError refuses to delete a topic, or to end its absoluteExpiry
// policy, while tasks with an absolute deadline, or the records that refuse
// their replay, still depend on that policy.
type ConflictError struct {
	TopicID string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("queue topic %q still holds tasks with an absolute deadline, or their replay records", e.TopicID)
}

// Unwrap gives the error the code domain.ErrTopicInUse.
func (e *ConflictError) Unwrap() error { return domain.ErrTopicInUse.Withf("%s", e.Error()) }

// UnavailableError reports a storage mode that cannot safely persist topics.
type UnavailableError struct {
	Reason string
}

func (e *UnavailableError) Error() string {
	return "queue topic administration unavailable: " + e.Reason
}

// Unwrap gives the error the code domain.ErrFeatureUnavailable.
func (e *UnavailableError) Unwrap() error { return domain.ErrFeatureUnavailable.Withf("%s", e.Error()) }
