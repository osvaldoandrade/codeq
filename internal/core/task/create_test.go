package task

import (
	"context"
	"strings"
	"testing"
)

func TestCreateHints(t *testing.T) {
	t.Parallel()
	plain := context.Background()
	for i, ctx := range []context.Context{plain, WithServerAttempts(plain), WithAcceptedPriority(plain), WithSingleUseKey(plain)} {
		if got, want := [3]bool{ServerAttempts(ctx), AcceptedPriority(ctx), SingleUseKey(ctx)}, [3]bool{i == 1, i == 2, i == 3}; got != want {
			t.Errorf("create %d is marked %v, want %v", i, got, want)
		}
	}
}

func TestASpentKeyNamesItsTask(t *testing.T) {
	t.Parallel()
	if err := (&SpentKeyError{TaskID: "t-1"}).Error(); !strings.Contains(err, "t-1") {
		t.Errorf("the error says %q", err)
	}
	if err := (&SpentKeyError{}).Error(); strings.Contains(err, "the task") {
		t.Errorf("the error speaks of a task that nobody knows: %q", err)
	}
}
