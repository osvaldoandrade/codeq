package services

import (
	"context"
	"errors"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
)

// The tests in this file hold the services to the outbound policy: a
// destination the operator does not allow is refused when a client registers
// it.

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
	svc := NewSchedulerService(stores.tasks, time.UTC, time.Now, 60, 50, 3, "fixed", 1, 900, WithWebhookPolicy(denyPrivate(t)))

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
	if _, err := svc.CreateTask(ctx, "render", `{}`, 0, "ftp://example.com", 3, "", "", "", time.Time{}, 0, scopeTenantA); !errors.Is(err, coretask.ErrInvalidWebhook) {
		t.Fatalf("malformed webhook: %v", err)
	}
	for _, webhook := range []string{"", "https://hooks.example.com/a", "http://8.8.8.8/hook"} {
		if _, err := svc.CreateTask(ctx, "render", `{}`, 0, webhook, 3, "", "", "", time.Time{}, 0, scopeTenantA); err != nil {
			t.Errorf("create with webhook %q: %v", webhook, err)
		}
	}
}
