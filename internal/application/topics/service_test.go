package topics

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

const testDeadLetterTopic = "events-dlq"

type fakeStore struct {
	topic   queuetopic.Topic
	err     error
	created bool
	changed bool
}

func (s *fakeStore) Upsert(_ context.Context, topic queuetopic.Topic) (queuetopic.Topic, bool, bool, error) {
	s.topic = topic
	return topic, s.created, s.changed, s.err
}

func (s *fakeStore) Get(_ context.Context, tenantID, topicName string) (queuetopic.Topic, error) {
	if s.err != nil {
		return queuetopic.Topic{}, s.err
	}
	return queuetopic.Topic{TenantID: tenantID, TopicName: topicName}, nil
}

func (s *fakeStore) Delete(_ context.Context, tenantID, topicName string) error {
	s.topic = queuetopic.Topic{TenantID: tenantID, TopicName: topicName}
	return s.err
}

func TestServiceUseCases(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{created: true}
	service := NewService(store, func() time.Time { return now })
	policy := queuetopic.Policy{PriorityTiers: []int{3, 1}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetterTopic}

	topic, created, changed, err := service.Upsert(context.Background(), "payments", "events", policy)
	if err != nil || !created || changed || topic.TopicID != "payments.events" {
		t.Fatalf("Upsert() = %#v, %t, %t, %v", topic, created, changed, err)
	}
	if _, _, _, err := service.Upsert(context.Background(), "bad tenant", "events", policy); err == nil {
		t.Fatal("Upsert() accepted invalid tenant")
	}

	got, err := service.Get(context.Background(), "payments", "events")
	if err != nil || got.TopicName != "events" {
		t.Fatalf("Get() = %#v, %v", got, err)
	}
	if _, err := service.Get(context.Background(), "payments", "bad.topic"); err == nil {
		t.Fatal("Get() accepted invalid topic")
	}
	if _, err := service.Get(context.Background(), "payments", "validation-dlq"); err != nil {
		t.Fatalf("Get(validation-dlq) error = %v", err)
	}

	if err := service.Delete(context.Background(), "payments", "events"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if store.topic.TopicName != "events" {
		t.Fatalf("Delete() topic = %#v", store.topic)
	}
	if err := service.Delete(context.Background(), "payments", "bad.topic"); err == nil {
		t.Fatal("Delete() accepted invalid topic")
	}
}

func TestServicePropagatesStoreErrors(t *testing.T) {
	t.Parallel()
	want := errors.New("storage failed")
	store := &fakeStore{err: want}
	service := NewService(store, nil)
	policy := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: testDeadLetterTopic}

	if _, _, _, err := service.Upsert(context.Background(), "payments", "events", policy); !errors.Is(err, want) {
		t.Fatalf("Upsert() error = %v", err)
	}
	if _, err := service.Get(context.Background(), "payments", "events"); !errors.Is(err, want) {
		t.Fatalf("Get() error = %v", err)
	}
	if err := service.Delete(context.Background(), "payments", "events"); !errors.Is(err, want) {
		t.Fatalf("Delete() error = %v", err)
	}
}

// A policy with a dispatch limit that not every node knows is refused until the
// cluster applies it. Any other policy is stored all along.
func TestDispatchLimitsWaitForTheCluster(t *testing.T) {
	t.Parallel()
	waiting := errors.New("the cluster is at version 1")
	store := &fakeStore{created: true}
	service := NewService(store, nil, WithDispatchLimits(func() error { return waiting }))
	put := func(change func(*queuetopic.Policy)) error {
		store.topic = queuetopic.Topic{}
		policy := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: testDeadLetterTopic, MaxConsumers: 3}
		change(&policy)
		_, _, _, err := service.Upsert(context.Background(), "payments", "events", policy)
		if stored := store.topic.TopicName != ""; stored != (err == nil) {
			t.Fatalf("Upsert(%+v) = %v, stored: %t", policy, err, stored)
		}
		return err
	}
	rate := func(p *queuetopic.Policy) { p.MaxDispatchPerSecond = 10 }
	invalid := func(p *queuetopic.Policy) { p.DispatchBurst = 5 } // a burst without a rate

	if err := put(func(*queuetopic.Policy) {}); err != nil {
		t.Fatalf("a policy without a dispatch limit: %v", err)
	}
	if err := put(rate); !errors.Is(err, waiting) {
		t.Fatalf("a rate that the cluster does not apply = %v, want %v", err, waiting)
	}
	// What is wrong with the request itself is reported first.
	var wrong *queuetopic.ValidationError
	if err := put(invalid); !errors.As(err, &wrong) {
		t.Fatalf("an invalid policy = %v, want a ValidationError", err)
	}
	waiting = nil
	if err := put(rate); err != nil {
		t.Fatalf("a rate that the cluster applies: %v", err)
	}
}

// What a policy says about the tasks of one concurrency key waits for the feature
// of that name, and for nothing else.
func TestKeyLimitsWaitForTheCluster(t *testing.T) {
	t.Parallel()
	pending := map[string]error{"rate": errors.New("no rates yet"), "keys": errors.New("no keys yet")}
	service := NewService(&fakeStore{}, nil,
		WithDispatchLimits(func() error { return pending["rate"] }),
		WithConcurrencyKeys(func() error { return pending["keys"] }))
	for name, tc := range map[string]struct {
		dispatch queuetopic.Dispatch
		waitsFor string
	}{
		"nothing":        {queuetopic.Dispatch{}, ""},
		"a rate":         {queuetopic.Dispatch{MaxDispatchPerSecond: 1, DispatchBurst: 2}, "rate"},
		"a limit":        {queuetopic.Dispatch{MaxInFlightPerKey: 2}, "keys"},
		"an order":       {queuetopic.Dispatch{Ordered: true}, "keys"},
		"rate and order": {queuetopic.Dispatch{MaxDispatchPerSecond: 1, Ordered: true}, "rate"},
	} {
		policy := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, Dispatch: tc.dispatch}
		if _, _, _, err := service.Upsert(context.Background(), "payments", "events", policy); !errors.Is(err, pending[tc.waitsFor]) {
			t.Errorf("%s: %v, want %v", name, err, pending[tc.waitsFor])
		}
	}
	delete(pending, "keys")
	policy := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, Dispatch: queuetopic.Dispatch{Ordered: true}}
	if _, _, _, err := service.Upsert(context.Background(), "payments", "events", policy); err != nil {
		t.Errorf("an order that the cluster applies: %v", err)
	}
}

func TestUnavailableServiceFailsClosed(t *testing.T) {
	t.Parallel()
	service := NewUnavailableService("raft replication unavailable")
	policy := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: testDeadLetterTopic}

	_, _, _, upsertErr := service.Upsert(context.Background(), "payments", "events", policy)
	_, getErr := service.Get(context.Background(), "payments", "events")
	deleteErr := service.Delete(context.Background(), "payments", "events")
	for _, err := range []error{upsertErr, getErr, deleteErr} {
		var unavailable *queuetopic.UnavailableError
		if !errors.As(err, &unavailable) {
			t.Fatalf("error = %v, want UnavailableError", err)
		}
	}
}

// TestServiceFollowsTheCluster: while the cluster has members of a release
// before v0.7.0, a topic must be one that they accept and understand.
func TestServiceFollowsTheCluster(t *testing.T) {
	t.Parallel()
	var pending error
	service := NewService(&fakeStore{}, nil, WithEnforcement(func() error { return pending }))
	for name, tc := range map[string]struct {
		policy        queuetopic.Policy
		before, after bool // accepted
	}{
		"as before v0.7.0":         {queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: testDeadLetterTopic}, true, true},
		"priority 10":              {queuetopic.Policy{PriorityTiers: []int{10}, MaxAttempts: 1, DeadLetterTopicRef: testDeadLetterTopic}, true, false},
		"without a dead-letter":    {queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1}, false, true},
		"with a retry":             {queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: testDeadLetterTopic, Retry: &queuetopic.Retry{Policy: "fixed", BaseSeconds: 1, MaxSeconds: 1}}, false, true},
		"with dead-letter keeping": {queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: testDeadLetterTopic, DLQRetentionSeconds: 60}, false, true},
	} {
		for _, now := range []struct {
			pending  error
			accepted bool
		}{{errors.New("a node is missing"), tc.before}, {nil, tc.after}} {
			pending = now.pending
			if _, _, _, err := service.Upsert(context.Background(), "payments", "events", tc.policy); (err == nil) != now.accepted {
				t.Errorf("%s, pending=%v: %v, want accepted=%v", name, now.pending, err, now.accepted)
			}
		}
	}
}
