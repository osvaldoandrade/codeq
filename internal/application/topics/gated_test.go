package topics

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

// The catalog opens while the server runs: the check is asked on every call.
func TestGatedStoreIsClosedUntilTheCatalogIsAvailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	inner := &fakeStore{created: true}
	closed := errors.New("the cluster is at version 0")
	service := NewService(NewGatedStore(inner, func() error { return closed }), nil)
	policy := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: testDeadLetterTopic}

	_, _, _, upsertErr := service.Upsert(ctx, "payments", "events", policy)
	_, getErr := service.Get(ctx, "payments", "events")
	deleteErr := service.Delete(ctx, "payments", "events")
	for _, err := range []error{upsertErr, getErr, deleteErr} {
		var unavailable *queuetopic.UnavailableError
		if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "the cluster is at version 0") {
			t.Fatalf("error = %v, want an UnavailableError with the reason", err)
		}
	}
	if inner.topic.TopicName != "" {
		t.Fatalf("a closed catalog was written: %+v", inner.topic)
	}
	// What is wrong with the request itself is still reported first.
	var invalid *queuetopic.ValidationError
	if _, err := service.Get(ctx, "payments", "bad.topic"); !errors.As(err, &invalid) {
		t.Fatalf("an invalid name on a closed catalog = %v", err)
	}

	closed = nil
	if _, created, _, err := service.Upsert(ctx, "payments", "events", policy); err != nil || !created || inner.topic.TopicName != "events" {
		t.Fatalf("Upsert on the open catalog = %t, %v", created, err)
	}
	if got, err := service.Get(ctx, "payments", "events"); err != nil || got.TopicName != "events" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if err := service.Delete(ctx, "payments", "events"); err != nil {
		t.Fatalf("Delete = %v", err)
	}
}
