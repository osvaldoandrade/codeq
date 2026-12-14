package task

import (
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestNormalizePriorityClampsToTheKeyRange(t *testing.T) {
	t.Parallel()
	tests := map[int]int{-100: 0, -1: 0, 0: 0, 5: 5, 9: 9, 10: 9, 1 << 30: 9}
	for input, want := range tests {
		if got := NormalizePriority(input); got != want {
			t.Errorf("NormalizePriority(%d) = %d, want %d", input, got, want)
		}
	}
}

func TestEnqueueLocation(t *testing.T) {
	t.Parallel()
	if got := EnqueueLocation(true); got != domain.LocationDelayed {
		t.Errorf("a delayed task waits in %q, want the delayed set", got)
	}
	if got := EnqueueLocation(false); got != domain.LocationPending {
		t.Errorf("a visible task waits in %q, want the pending queue", got)
	}
}

func TestAwaitsDelayedMove(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		status   domain.TaskStatus
		location domain.TaskLocation
		want     bool
	}{
		{"pending in the delayed set", domain.StatusPending, domain.LocationDelayed, true},
		{"pending task written before locations existed", domain.StatusPending, "", true},
		{"pending but already moved to the queue", domain.StatusPending, domain.LocationPending, false},
		{"claimed while its delayed key was stale", domain.StatusInProgress, domain.LocationDelayed, false},
		{"dead-lettered", domain.StatusPending, domain.LocationDLQ, false},
	}
	for _, tt := range tests {
		task := &domain.Task{Status: tt.status, LastKnownLocation: tt.location}
		if got := AwaitsDelayedMove(task); got != tt.want {
			t.Errorf("%s: AwaitsDelayedMove = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestAbsoluteReplayChangedOnlyGuardsTasksWithADeadline(t *testing.T) {
	t.Parallel()
	deadline := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	absolute := &domain.Task{Command: "render", Payload: `{"a":1}`, ExpiresAt: &deadline}
	relative := &domain.Task{Command: "render", Payload: `{"a":1}`}

	if AbsoluteReplayChanged(nil, "render", `{"a":1}`) {
		t.Error("no existing task: nothing can have changed")
	}
	if AbsoluteReplayChanged(absolute, "render", `{"a":1}`) {
		t.Error("an identical replay must be accepted")
	}
	if !AbsoluteReplayChanged(absolute, "render", `{"a":2}`) {
		t.Error("a replay with another payload must be refused")
	}
	if !AbsoluteReplayChanged(absolute, "export", `{"a":1}`) {
		t.Error("a replay with another command must be refused")
	}
	if AbsoluteReplayChanged(relative, "export", `{"a":2}`) {
		t.Error("a task without an absolute deadline is not guarded by this rule")
	}
}
