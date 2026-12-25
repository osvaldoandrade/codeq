package schedule

import (
	"errors"
	"fmt"
	"testing"
)

// Handlers map these errors to HTTP statuses with errors.As, so each type
// must survive wrapping and keep a message that names what went wrong.
func TestErrorsSurviveWrappingAndNameTheirSubject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		err  error
		want string
		is   func(error) bool
	}{
		{
			err:  &ValidationError{Field: "cron", Message: "five fields required"},
			want: "invalid cron: five fields required",
			is:   func(err error) bool { var target *ValidationError; return errors.As(err, &target) },
		},
		{
			err:  &NotFoundError{ScheduleID: "nightly"},
			want: `schedule "nightly" not found`,
			is:   func(err error) bool { var target *NotFoundError; return errors.As(err, &target) },
		},
		{
			err:  &UnavailableError{Reason: "catalog protocol off"},
			want: "schedules unavailable: catalog protocol off",
			is:   func(err error) bool { var target *UnavailableError; return errors.As(err, &target) },
		},
	}
	for _, tt := range tests {
		if got := tt.err.Error(); got != tt.want {
			t.Errorf("Error() = %q, want %q", got, tt.want)
		}
		if wrapped := fmt.Errorf("upsert: %w", tt.err); !tt.is(wrapped) {
			t.Errorf("%T is not recoverable with errors.As after wrapping", tt.err)
		}
	}
}
