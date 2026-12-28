package task

import (
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A task that ended before the cluster kept finished tasks has no FinishedAt.
// Nothing changes it after its end, so its last change is when it ended.
func TestEndRecordNamesTheEndOfTheTask(t *testing.T) {
	t.Parallel()
	finished := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	changed := finished.Add(-time.Hour)
	for _, tc := range []struct {
		finishedAt *time.Time
		want       time.Time
	}{{&finished, finished}, {nil, changed}} {
		got := EndRecord(&domain.Task{ID: "t", Status: domain.StatusFailed, Error: "no disk", UpdatedAt: changed, FinishedAt: tc.finishedAt})
		if got.TaskID != "t" || got.Status != domain.StatusFailed || got.Error != "no disk" || !got.CompletedAt.Equal(tc.want) {
			t.Errorf("a task finished at %v ended as %+v, want it at %v", tc.finishedAt, got, tc.want)
		}
	}
}
