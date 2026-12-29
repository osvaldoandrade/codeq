package tasks

import (
	"context"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
)

func createExpiryContext(ctx context.Context, value string) (context.Context, error) {
	if value == "" {
		return ctx, nil
	}
	deadline, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || deadline.IsZero() {
		return nil, errInvalidExpiresAt
	}
	return coretask.WithExpiry(ctx, deadline), nil
}
