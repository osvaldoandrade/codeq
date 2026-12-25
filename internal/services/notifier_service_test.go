package services

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestNewNotifierServiceDefaults(t *testing.T) {
	repo := openPebbleStores(t).subs

	tests := []struct {
		name      string
		minNotify int
	}{
		{"zero minNotify", 0},
		{"negative minNotify", -1},
		{"positive minNotify", 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := NewNotifierService(repo, slog.Default(), "secret", tt.minNotify, nil, ratelimit.Bucket{}, nil)
			if svc == nil {
				t.Fatal("Expected service to be non-nil")
			}
		})
	}
}

func TestNotifierServiceNotifyQueueReadyNoSubscriptions(t *testing.T) {
	repo := openPebbleStores(t).subs
	svc := NewNotifierService(repo, slog.Default(), "secret", 5, nil, ratelimit.Bucket{}, nil)

	// Should not panic with no subscriptions
	ctx := context.Background()
	svc.NotifyQueueReady(ctx, domain.CmdGenerateMaster, subscriptionTestTenant)
}

func TestNotifierServiceNotifyQueueReadyWithSubscription(t *testing.T) {
	repo := openPebbleStores(t).subs
	svc := NewNotifierService(repo, slog.Default(), "secret", 5, nil, ratelimit.Bucket{}, nil)

	// Create a subscription
	sub := domain.Subscription{
		TenantID:           subscriptionTestTenant,
		CallbackURL:        "https://example.com/callback",
		EventTypes:         []domain.Command{domain.CmdGenerateMaster},
		DeliveryMode:       "fanout",
		MinIntervalSeconds: 30,
	}
	_, _ = repo.Create(context.Background(), sub, 3600)

	// Notify (will try to send HTTP request but that's async)
	ctx := context.Background()
	svc.NotifyQueueReady(ctx, domain.CmdGenerateMaster, subscriptionTestTenant)

	// Just verify it doesn't panic
	time.Sleep(100 * time.Millisecond)
}
