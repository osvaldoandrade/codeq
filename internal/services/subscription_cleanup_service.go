package services

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/repository"
)

// SubscriptionCleanupService removes the subscriptions that have expired.
type SubscriptionCleanupService interface {
	// Start runs the cleanup on a timer until ctx is done. wait returns when it
	// has ended. Until then it may read the store, which must stay open.
	Start(ctx context.Context) (wait func())
}

type subscriptionCleanupService struct {
	repo     repository.SubscriptionRepository
	logger   *slog.Logger
	interval time.Duration
}

func NewSubscriptionCleanupService(repo repository.SubscriptionRepository, logger *slog.Logger, intervalSeconds int) SubscriptionCleanupService {
	if intervalSeconds <= 0 {
		intervalSeconds = 60
	}
	return &subscriptionCleanupService{
		repo:     repo,
		logger:   logger,
		interval: time.Duration(intervalSeconds) * time.Second,
	}
}

// Start starts the loop, see SubscriptionCleanupService.
func (s *subscriptionCleanupService) Start(ctx context.Context) (wait func()) {
	var loop sync.WaitGroup
	loop.Go(func() { s.run(ctx) })
	return loop.Wait
}

func (s *subscriptionCleanupService) run(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			removed, err := s.repo.CleanupExpired(ctx, 1000, time.Now())
			if err != nil {
				s.logger.Warn("subscription cleanup failed", "err", err)
				continue
			}
			if removed > 0 {
				s.logger.Info("subscription cleanup removed", "count", removed)
			}
		}
	}
}
