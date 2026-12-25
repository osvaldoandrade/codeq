package services

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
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

// TestAFailedNotificationDoesNotShowItsURL: the callback of a subscription can
// hold credentials, and the error of a request holds the callback.
func TestAFailedNotificationDoesNotShowItsURL(t *testing.T) {
	recorded := spans.Record(t)
	var log strings.Builder
	client := &http.Client{Transport: brokenNetwork{syscall.ECONNREFUSED}}
	svc, ok := NewNotifierService(openPebbleStores(t).subs, slog.New(slog.NewTextHandler(&log, nil)), "", 5, nil, ratelimit.Bucket{}, client).(*notifierService)
	if !ok {
		t.Fatal("unexpected notifier service type")
	}
	svc.dispatch(t.Context(), domain.Subscription{ID: "sub-1", CallbackURL: "https://user:s3cret@receiver/s3cret?token=s3cret"}, "render")
	if line := log.String(); !strings.Contains(line, `msg="notify failed" subscription=sub-1 host=receiver err="connection refused"`) || strings.Contains(line, "s3cret") {
		t.Errorf("the log says %q", line)
	}
	seen := recorded.GetSpans()
	if len(seen) != 1 {
		t.Fatalf("%d spans, want the one of the notification", len(seen))
	}
	if shown := fmt.Sprintf("%+v %+v %+v", seen[0].Attributes, seen[0].Events, seen[0].Status); !strings.Contains(shown, "connection refused") || strings.Contains(shown, "s3cret") {
		t.Errorf("the span says %s", shown)
	}
}
