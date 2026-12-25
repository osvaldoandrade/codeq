package task

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestCancelNamesTheTaskItsCallerMayCancel: an ID alone is not enough. It can
// have changed hands since the caller was allowed to cancel its task.
func TestCancelNamesTheTaskItsCallerMayCancel(t *testing.T) {
	t.Parallel()
	c := Cancel{TaskID: "t", TenantID: "acme", Command: "render"}
	for name, tt := range map[string]struct {
		task domain.Task
		want bool
	}{
		"the same task":      {domain.Task{ID: "t", TenantID: "acme", Command: "render"}, true},
		"another ID":         {domain.Task{ID: "u", TenantID: "acme", Command: "render"}, false},
		"of another tenant":  {domain.Task{ID: "t", TenantID: "globex", Command: "render"}, false},
		"of another command": {domain.Task{ID: "t", TenantID: "acme", Command: "cf-logs"}, false},
	} {
		if got := c.Names(&tt.task); got != tt.want {
			t.Errorf("%s: Names = %v, want %v", name, got, tt.want)
		}
	}
}

func TestCancelReasonIsBounded(t *testing.T) {
	t.Parallel()
	for size, valid := range map[int]bool{0: true, MaxCancelReason: true, MaxCancelReason + 1: false} {
		err := Cancel{Reason: strings.Repeat("r", size)}.Validate()
		if (err == nil) != valid || (err != nil) != errors.Is(err, domain.ErrInvalidRequest) {
			t.Errorf("a reason of %d bytes: %v, want valid = %v", size, err, valid)
		}
	}
}

func TestAlreadyFinished(t *testing.T) {
	t.Parallel()
	for status, refused := range map[domain.TaskStatus]bool{
		domain.StatusPending:    false,
		domain.StatusInProgress: false,
		domain.StatusCancelled:  false, // repeating a cancel is no mistake
		domain.StatusCompleted:  true,
		domain.StatusFailed:     true,
	} {
		if err := AlreadyFinished(&domain.Task{Status: status}); errors.Is(err, domain.ErrTaskAlreadyFinished) != refused || (err != nil) != refused {
			t.Errorf("%s: %v, want refused = %v", status, err, refused)
		}
	}
	// A dead letter can still be removed, and the answer says how.
	if err := AlreadyFinished(&domain.Task{Status: domain.StatusFailed}); !strings.Contains(err.Error(), "DELETE") {
		t.Errorf("a failed task: %v, want it to name DELETE", err)
	}
}

func TestCancelRequestOfARunEndsWithIt(t *testing.T) {
	t.Parallel()
	task := &domain.Task{Status: domain.StatusInProgress}
	if CancelRequested(task) {
		t.Fatal("a task nobody asked to cancel has a request")
	}
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	RequestCancel(task, "superseded", at)
	if !CancelRequested(task) || !task.CancelRequestedAt.Equal(at) || task.CancelReason != "superseded" || task.Status != domain.StatusInProgress {
		t.Fatalf("after the request the task is %+v", task)
	}
	ForgetCancel(task)
	if CancelRequested(task) || task.CancelReason != "" {
		t.Fatalf("a new run has the request of the one before: %+v", task)
	}
}

// TestOutcomeMay: a worker cannot withdraw a task on its own.
func TestOutcomeMay(t *testing.T) {
	t.Parallel()
	now := time.Now()
	plain, requested := &domain.Task{}, &domain.Task{CancelRequestedAt: &now}
	for _, status := range []domain.TaskStatus{domain.StatusCompleted, domain.StatusFailed} {
		if err := errors.Join(OutcomeMay(plain, status), OutcomeMay(requested, status)); err != nil {
			t.Errorf("%s: %v", status, err)
		}
	}
	if err := OutcomeMay(plain, domain.StatusCancelled); !errors.Is(err, domain.ErrCancelNotRequested) {
		t.Errorf("CANCELLED without a request: %v, want ErrCancelNotRequested", err)
	}
	if err := OutcomeMay(requested, domain.StatusCancelled); err != nil {
		t.Errorf("CANCELLED after a request: %v", err)
	}
}

func TestResultsOfACancelledTaskSayWhy(t *testing.T) {
	t.Parallel()
	at := time.Now()
	if got := CancelledResult("t", "superseded", at); got.TaskID != "t" || got.Status != domain.StatusCancelled || got.Error != "superseded" || !got.CompletedAt.Equal(at) {
		t.Errorf("the result of a task without one from its worker: %+v", got)
	}
	task := &domain.Task{CancelReason: "superseded"}
	for _, tt := range []struct {
		status     domain.TaskStatus
		said, want string
	}{
		{domain.StatusCancelled, "", "superseded"},
		{domain.StatusCancelled, "stopped after 40 rows", "stopped after 40 rows"},
		{domain.StatusCompleted, "", ""}, // the cancel came too late
		{domain.StatusFailed, "no disk", "no disk"},
	} {
		if got := SettledResult(task, domain.ResultRecord{Status: tt.status, Error: tt.said}); got.Error != tt.want || got.Status != tt.status {
			t.Errorf("%s with the error %q is stored as %+v, want the error %q", tt.status, tt.said, got, tt.want)
		}
	}
}
