package services

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// countedCleanups counts the runs of the cleanup that have ended.
type countedCleanups struct {
	repository.SubscriptionRepository
	ended atomic.Int32
}

func (c *countedCleanups) CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error) {
	defer c.ended.Add(1)
	return c.SubscriptionRepository.CleanupExpired(ctx, limit, before)
}

func TestSubscriptionCleanupStopsOnCancel(t *testing.T) {
	subs := &countedCleanups{SubscriptionRepository: openPebbleStores(t).subs}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := NewSubscriptionCleanupService(subs, slog.Default(), 1).Start(ctx)
	wait.Until(t, wait.DefaultTimeout, "the cleanup to run", func() bool { return subs.ended.Load() > 0 })
	cancel()
	stopped()
}
