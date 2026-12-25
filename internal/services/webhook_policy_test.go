package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the services to the outbound policy: a
// destination the operator does not allow is refused when a client registers
// it, and never called.

func denyPrivate(t *testing.T) *webhookpolicy.Policy {
	t.Helper()
	policy, err := webhookpolicy.New(webhookpolicy.Config{DenyPrivateNetworks: true})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func TestCreateTaskRefusesAWebhookThePolicyDoesNotAllow(t *testing.T) {
	ctx := context.Background()
	stores := openPebbleStores(t)
	svc := NewSchedulerService(stores.tasks, nil, nil, time.UTC, time.Now, 60, 50, 3, "fixed", 1, 900, WithWebhookPolicy(denyPrivate(t)))

	for _, webhook := range []string{"http://127.0.0.1:9000/hook", "http://10.0.0.5/hook", "http://169.254.169.254/latest", "http://[::1]/hook"} {
		task, err := svc.CreateTask(ctx, "render", `{}`, 0, webhook, 3, "", "", "", time.Time{}, 0, scopeTenantA)
		if task != nil || !webhookpolicy.IsDenied(err) {
			t.Errorf("create with webhook %s = %+v, %v; want a refusal by the policy", webhook, task, err)
		}
	}
	if stats, err := svc.QueueStats(ctx, "render", scopeTenantA); err != nil || stats.Ready != 0 {
		t.Fatalf("refused creates left %+v in the queue (%v)", stats, err)
	}
	// The shape check still answers first, with its own message.
	if _, err := svc.CreateTask(ctx, "render", `{}`, 0, "ftp://example.com", 3, "", "", "", time.Time{}, 0, scopeTenantA); !errors.Is(err, errInvalidWebhook) {
		t.Fatalf("malformed webhook: %v", err)
	}
	for _, webhook := range []string{"", "https://hooks.example.com/a", "http://8.8.8.8/hook"} {
		if _, err := svc.CreateTask(ctx, "render", `{}`, 0, webhook, 3, "", "", "", time.Time{}, 0, scopeTenantA); err != nil {
			t.Errorf("create with webhook %q: %v", webhook, err)
		}
	}
}

func TestSubscriptionRefusesACallbackThePolicyDoesNotAllow(t *testing.T) {
	ctx := context.Background()
	stores := openPebbleStores(t)
	svc := NewSubscriptionService(stores.subs, denyPrivate(t))

	sub, err := svc.Create(ctx, scopeTenantA, "http://192.168.1.10/notify", []domain.Command{"render"}, "", "", 60, 0)
	if sub != nil || !webhookpolicy.IsDenied(err) {
		t.Fatalf("create = %+v, %v; want a refusal by the policy", sub, err)
	}
	if stores.subs.HasActive(ctx, "render", scopeTenantA) {
		t.Fatal("a refused subscription was stored")
	}
	if _, err := svc.Create(ctx, scopeTenantA, "not-a-url", []domain.Command{"render"}, "", "", 60, 0); !errors.Is(err, errInvalidCallbackURL) {
		t.Fatalf("malformed callback: %v", err)
	}
	if _, err := svc.Create(ctx, scopeTenantA, "https://worker.example.com/notify", []domain.Command{"render"}, "", "", 60, 0); err != nil {
		t.Fatalf("allowed callback: %v", err)
	}
}

// attemptCounter counts the requests a client tries to send.
type attemptCounter struct {
	next     http.RoundTripper
	attempts atomic.Int64
}

func (a *attemptCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	a.attempts.Add(1)
	return a.next.RoundTrip(req)
}

// TestRefusedResultCallbackIsDroppedNotRetried: a callback whose destination
// the policy refuses is tried once. The listener it points at, reached by a
// name that resolves to the loopback interface, receives nothing.
func TestRefusedResultCallbackIsDroppedNotRetried(t *testing.T) {
	var hits atomic.Int64
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	t.Cleanup(listener.Close)
	_, port, err := net.SplitHostPort(listener.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	guarded := denyPrivate(t).HTTPClient(5 * time.Second)
	counter := &attemptCounter{next: guarded.Transport}
	client := &http.Client{Timeout: guarded.Timeout, Transport: counter}
	t.Cleanup(guarded.CloseIdleConnections)
	// Five attempts a second apart: a retried refusal would be counted.
	svc, ok := NewResultCallbackService(slog.Default(), "", 5, 1, 1, nil, ratelimit.Bucket{}, client).(*resultCallbackService)
	if !ok {
		t.Fatal("unexpected callback service type")
	}

	for _, host := range []string{"localhost", "127.0.0.1"} {
		before := counter.attempts.Load()
		svc.sendWithRetry(context.Background(), "render", "http://"+net.JoinHostPort(host, port)+"/hook", []byte(`{}`))
		if got := counter.attempts.Load() - before; got != 1 {
			t.Errorf("callback to %s was attempted %d times, want once", host, got)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d refused callbacks reached the listener", hits.Load())
	}
}

// brokenNetwork fails every request with err.
type brokenNetwork struct{ err error }

func (n brokenNetwork) RoundTrip(*http.Request) (*http.Response, error) { return nil, n.err }

// TestAFailedResultCallbackDoesNotShowItsURL: the webhook of a task can hold
// credentials, and the error of a request holds the webhook.
func TestAFailedResultCallbackDoesNotShowItsURL(t *testing.T) {
	recorded := spans.Record(t)
	denied := denyPrivate(t).Check("http://10.0.0.5/hook")
	for name, tc := range map[string]struct {
		err       error
		attempts  int
		line, why string
	}{
		"refused by the policy": {denied, 1, `msg="result callback refused by the outbound policy" host=receiver err="destination not allowed: `, "destination not allowed: "},
		"no connection":         {syscall.ECONNREFUSED, 2, `msg="result callback failed" host=receiver`, "connection refused"},
	} {
		synctest.Test(t, func(t *testing.T) {
			recorded.Reset()
			var log strings.Builder
			client := &http.Client{Transport: brokenNetwork{tc.err}}
			svc, ok := NewResultCallbackService(slog.New(slog.NewTextHandler(&log, nil)), "", 2, 1, 1, nil, ratelimit.Bucket{}, client).(*resultCallbackService)
			if !ok {
				t.Fatal("unexpected callback service type")
			}
			svc.sendWithRetry(context.Background(), "render", "https://user:s3cret@receiver/s3cret?token=s3cret", []byte(`{}`))
			if line := log.String(); !strings.Contains(line, tc.line) || strings.Contains(line, "s3cret") {
				t.Errorf("%s: the log says %q", name, line)
			}
			seen := recorded.GetSpans()
			if len(seen) != tc.attempts {
				t.Errorf("%s: %d spans, want one for each of %d attempts", name, len(seen), tc.attempts)
			}
			for _, span := range seen {
				if shown := fmt.Sprintf("%+v %+v %+v", span.Attributes, span.Events, span.Status); !strings.Contains(shown, tc.why) || strings.Contains(shown, "s3cret") {
					t.Errorf("%s: the span says %s", name, shown)
				}
			}
		})
	}
}
