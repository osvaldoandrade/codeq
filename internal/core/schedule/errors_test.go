package schedule

import (
	"errors"
	"fmt"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Each type must survive wrapping, keep a message that names what went wrong
// and tell a client that message with its code.
func TestErrorsSurviveWrappingAndNameTheirSubject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		err  error
		want string
		is   func(error) bool
		code *domain.Error
	}{
		{
			err:  &ValidationError{Field: "cron", Message: "five fields required"},
			want: "invalid cron: five fields required",
			is:   func(err error) bool { var target *ValidationError; return errors.As(err, &target) },
			code: domain.ErrValidationFailed,
		},
		{
			err:  &NotFoundError{ScheduleID: "nightly"},
			want: `schedule "nightly" not found`,
			is:   func(err error) bool { var target *NotFoundError; return errors.As(err, &target) },
			code: domain.ErrNotFound,
		},
		{
			err:  &UnavailableError{Reason: "schedule service not configured"},
			want: "schedules unavailable: schedule service not configured",
			is:   func(err error) bool { var target *UnavailableError; return errors.As(err, &target) },
			code: domain.ErrFeatureUnavailable,
		},
		{
			err:  &CommandDeniedError{Command: "cf-logs"},
			want: `the token does not cover the command "cf-logs" of the schedule`,
			is:   func(err error) bool { var target *CommandDeniedError; return errors.As(err, &target) },
			code: domain.ErrEventTypeNotAllowed,
		},
	}
	for _, tt := range tests {
		if got := tt.err.Error(); got != tt.want {
			t.Errorf("Error() = %q, want %q", got, tt.want)
		}
		if wrapped := fmt.Errorf("upsert: %w", tt.err); !tt.is(wrapped) {
			t.Errorf("%T is not recoverable with errors.As after wrapping", tt.err)
		}
		if told := domain.AsError(fmt.Errorf("upsert: %w", tt.err)); told.Code != tt.code.Code || told.Message != tt.want {
			t.Errorf("%T tells a client %v, want the code %s with its own text", tt.err, told, tt.code.Code)
		}
	}
	if got := (&ValidationError{Field: "cron"}).InvalidField(); got != "cron" {
		t.Errorf("InvalidField() = %q", got)
	}
}
