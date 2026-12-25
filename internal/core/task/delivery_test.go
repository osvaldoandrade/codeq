package task

import (
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestAttemptsSpent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                       string
		attempts, own, serverLimit int
		want                       bool
	}{
		{"first of three deliveries", 1, 3, 5, false},
		{"last of three deliveries", 3, 3, 5, true},
		{"more deliveries than the limit, counted by an older release", 4, 3, 5, true},
		{"the limit of the task wins over a lower one of the server", 3, 5, 2, false},
		{"no limit of its own, below the server's", 1, 0, 2, false},
		{"no limit of its own, at the server's", 2, 0, 2, true},
		{"a negative limit is no limit", 1, -1, 2, false},
		{"no limit anywhere means one delivery", 1, 0, 0, true},
		{"one delivery is guaranteed", 0, 0, 0, false},
	} {
		task := &domain.Task{Attempts: tt.attempts, MaxAttempts: tt.own}
		if got := AttemptsSpent(task, Limits{MaxAttempts: tt.serverLimit}); got != tt.want {
			t.Errorf("%s: AttemptsSpent = %v, want %v", tt.name, got, tt.want)
		}
	}
}
