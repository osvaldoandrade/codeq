package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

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

// TestNotifierServiceNotifyQueueReadyWithSubscription: a subscriber gets one
// signed call about its command, and none again within its MinIntervalSeconds.
// The receiver is local. NotifyQueueReady returns when it has answered.
func TestNotifierServiceNotifyQueueReadyWithSubscription(t *testing.T) {
	type callback struct {
		EventType, ClaimURL string
		signed              bool
	}
	calls := make(chan callback, 2)
	worker := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got := callback{signed: r.Header.Get("X-CodeQ-Signature") != ""}
		_ = json.NewDecoder(r.Body).Decode(&got)
		calls <- got
	}))
	defer worker.Close()
	repo := openPebbleStores(t).subs
	svc := NewNotifierService(repo, slog.Default(), "secret", 5, nil, ratelimit.Bucket{}, worker.Client())

	// Create a subscription
	sub := domain.Subscription{
		TenantID:           subscriptionTestTenant,
		CallbackURL:        worker.URL + "/callback",
		EventTypes:         []domain.Command{domain.CmdGenerateMaster},
		DeliveryMode:       "fanout",
		MinIntervalSeconds: 30,
	}
	ctx := context.Background()
	if _, err := repo.Create(ctx, sub, 3600); err != nil {
		t.Fatal(err)
	}

	svc.NotifyQueueReady(ctx, domain.CmdGenerateMaster, subscriptionTestTenant)
	svc.NotifyQueueReady(ctx, domain.CmdGenerateMaster, subscriptionTestTenant)
	if len(calls) != 1 {
		t.Fatalf("the subscriber was called %d times, want once", len(calls))
	}
	if got, want := <-calls, (callback{string(domain.CmdGenerateMaster), "/v1/codeq/tasks/claim", true}); got != want {
		t.Errorf("the subscriber was called with %+v, want %+v", got, want)
	}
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
