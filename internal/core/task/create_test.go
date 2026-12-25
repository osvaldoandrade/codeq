package task

import (
	"context"
	"testing"
)

func TestCreateHints(t *testing.T) {
	t.Parallel()
	plain := context.Background()
	if ServerAttempts(plain) || AcceptedPriority(plain) {
		t.Error("a create nobody marked is marked")
	}
	if attempts := WithServerAttempts(plain); !ServerAttempts(attempts) || AcceptedPriority(attempts) {
		t.Error("WithServerAttempts marks something else")
	}
	if priority := WithAcceptedPriority(plain); ServerAttempts(priority) || !AcceptedPriority(priority) {
		t.Error("WithAcceptedPriority marks something else")
	}
}
