package schedule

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

// NotFoundError reports that a tenant-scoped schedule does not exist.
type NotFoundError struct {
	ScheduleID string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("schedule %q not found", e.ScheduleID)
}

// Unwrap gives the error the code domain.ErrNotFound.
func (e *NotFoundError) Unwrap() error { return domain.ErrNotFound.Withf("%s", e.Error()) }

// CommandGrant says which commands a caller may create tasks for.
// internal/commandgrant implements it.
type CommandGrant interface {
	MayCreate(cmd domain.Command) bool
}

// CommandDeniedError refuses a manual run: the caller may not create a task for
// the command of the schedule.
type CommandDeniedError struct {
	Command domain.Command
}

func (e *CommandDeniedError) Error() string {
	return fmt.Sprintf("the token does not cover the command %q of the schedule", string(e.Command))
}

// Unwrap gives the error the code domain.ErrEventTypeNotAllowed.
func (e *CommandDeniedError) Unwrap() error {
	return domain.ErrEventTypeNotAllowed.Withf("%s", e.Error())
}

// UnavailableError reports a deployment mode that cannot run schedules
// safely (see ADR 0006).
type UnavailableError struct {
	Reason string
}

func (e *UnavailableError) Error() string {
	return "schedules unavailable: " + e.Reason
}

// Unwrap gives the error the code domain.ErrFeatureUnavailable.
func (e *UnavailableError) Unwrap() error { return domain.ErrFeatureUnavailable.Withf("%s", e.Error()) }
