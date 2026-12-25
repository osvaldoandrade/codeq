package schedules

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

// refusing is a webhook policy that refuses every destination but allowed.
type refusing struct {
	allowed string
	asked   []string
}

var errRefused = errors.New("destination not allowed")

func (r *refusing) Check(rawURL string) error {
	r.asked = append(r.asked, rawURL)
	if rawURL == r.allowed {
		return nil
	}
	return errRefused
}

// upserts counts the schedules that reach the store.
type upserts struct {
	memStore
	stored int
}

func (u *upserts) Upsert(_ context.Context, desired schedule.Schedule) (schedule.Schedule, bool, error) {
	u.stored++
	return desired, true, nil
}

// TestUpsertAppliesTheWebhookPolicy: a schedule is a standing order to create
// tasks, so its webhook is held to the outbound policy when it is written.
func TestUpsertAppliesTheWebhookPolicy(t *testing.T) {
	ctx := context.Background()
	const allowed = "https://hooks.example.com/schedule"
	policy := &refusing{allowed: allowed}
	store := &upserts{}
	svc := NewService(store, ParseCron, time.Now, WithWebhookPolicy(policy))
	spec := func(webhook string) schedule.Spec {
		return schedule.Spec{Cron: "@hourly", Command: "SYNC", Webhook: webhook}
	}

	if _, _, err := svc.Upsert(ctx, "acme", "nightly", spec("http://10.0.0.5/hook")); !errors.Is(err, errRefused) {
		t.Fatalf("refused webhook: %v, want the policy's error", err)
	}
	if store.stored != 0 {
		t.Fatal("a schedule with a refused webhook was stored")
	}
	// A malformed webhook fails the schedule's own validation first.
	var validation *schedule.ValidationError
	if _, _, err := svc.Upsert(ctx, "acme", "nightly", spec("ftp://example.com")); !errors.As(err, &validation) || validation.Field != "webhook" {
		t.Fatalf("malformed webhook: %v, want a validation error", err)
	}
	if _, created, err := svc.Upsert(ctx, "acme", "nightly", spec(allowed)); err != nil || !created {
		t.Fatalf("allowed webhook: created=%v err=%v", created, err)
	}
	// A schedule without a webhook has nothing to check.
	if _, _, err := svc.Upsert(ctx, "acme", "nightly", spec("")); err != nil {
		t.Fatalf("no webhook: %v", err)
	}
	if store.stored != 2 || len(policy.asked) != 2 {
		t.Fatalf("stored %d schedules after asking the policy about %q", store.stored, policy.asked)
	}
}

func TestUpsertWithoutAPolicyChecksOnlyTheShape(t *testing.T) {
	store := &upserts{}
	svc := NewService(store, ParseCron, nil)
	if _, _, err := svc.Upsert(context.Background(), "acme", "nightly", schedule.Spec{Cron: "@hourly", Command: "SYNC", Webhook: "http://10.0.0.5/hook"}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if store.stored != 1 {
		t.Fatalf("stored %d schedules, want 1", store.stored)
	}
}
