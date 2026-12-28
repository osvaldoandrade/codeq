package schedules

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/pkg/domain"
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

// topicOfSync is what the topic of one queue wants of its tasks.
type topicOfSync struct {
	allowed []int
	expires bool
	err     error // of either question
}

func (p topicOfSync) AllowsPriority(_ context.Context, cmd domain.Command, tenantID string, priority int) (bool, error) {
	if cmd != "SYNC" || tenantID != "acme" {
		return false, errors.New("asked about another queue")
	}
	return slices.Contains(p.allowed, priority), p.err
}

func (p topicOfSync) RequiresExpiry(_ context.Context, cmd domain.Command, tenantID string) (bool, error) {
	if cmd != "SYNC" || tenantID != "acme" {
		return false, errors.New("asked about another queue")
	}
	return p.expires, p.err
}

// TestUpsertRefusesATopicWithAbsoluteExpiry: it wants an expiresAt in every task,
// and a schedule has none to give.
func TestUpsertRefusesATopicWithAbsoluteExpiry(t *testing.T) {
	store := &upserts{}
	topic := topicOfSync{allowed: []int{0}, expires: true}
	_, _, err := NewService(store, ParseCron, time.Now, WithQueuePolicy(topic)).
		Upsert(context.Background(), "acme", "nightly", schedule.Spec{Cron: "@hourly", Command: "SYNC"})
	if refused, ok := errors.AsType[*schedule.ValidationError](err); !ok || refused.Field != "command" || store.stored != 0 {
		t.Fatalf("%v with %d schedules stored, want the command refused", err, store.stored)
	}
}

// TestUpsertAppliesThePriorityPolicy: a schedule whose tasks the queue would
// refuse is refused itself, when somebody is there to read why.
func TestUpsertAppliesThePriorityPolicy(t *testing.T) {
	ctx := context.Background()
	store := &upserts{}
	spec := func(priority int) schedule.Spec {
		return schedule.Spec{Cron: "@hourly", Command: "SYNC", Priority: priority}
	}
	svc := NewService(store, ParseCron, time.Now, WithQueuePolicy(topicOfSync{allowed: []int{3, 5}}))
	for priority, allowed := range map[int]bool{0: false, 3: true, 4: false, 5: true} {
		before := store.stored
		_, _, err := svc.Upsert(ctx, "acme", "nightly", spec(priority))
		if refused, ok := errors.AsType[*schedule.ValidationError](err); allowed && err != nil || !allowed && (!ok || refused.Field != "priority") {
			t.Errorf("priority %d: %v, want allowed=%v", priority, err, allowed)
		}
		if (store.stored > before) != allowed {
			t.Errorf("priority %d: stored=%v", priority, store.stored > before)
		}
	}
	fault := errors.New("catalog unavailable")
	svc = NewService(store, ParseCron, time.Now, WithQueuePolicy(topicOfSync{allowed: []int{3}, err: fault}))
	if _, _, err := svc.Upsert(ctx, "acme", "nightly", spec(3)); !errors.Is(err, fault) {
		t.Errorf("a policy that cannot be read: %v", err)
	}
}
