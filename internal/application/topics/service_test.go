package topics

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const testDeadLetterTopic = "events-dlq"

type fakeStore struct {
	topic   queuetopic.Topic
	listed  string // the last page that was asked for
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

func (s *fakeStore) List(_ context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error) {
	s.listed = fmt.Sprintf("%d of %s behind %q", limit, tenantID, cursor)
	return queuetopic.Page{Topics: []queuetopic.Topic{{TenantID: tenantID}}, NextCursor: "next"}, s.err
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

func TestListAsksTheStoreForAPageOfTheTenant(t *testing.T) {
	t.Parallel()
	store := &fakeStore{}
	service := NewService(store, nil)
	for limit, size := range map[int]int{0: paging.DefaultSize, 7: 7, paging.MaxSize: paging.MaxSize} {
		page, err := service.List(t.Context(), "payments", limit, "last")
		if want := fmt.Sprintf(`%d of payments behind "last"`, size); err != nil || store.listed != want {
			t.Errorf("a limit of %d: asked for %s, %v; want %s", limit, store.listed, err, want)
		}
		if len(page.Topics) != 1 || page.NextCursor != "next" {
			t.Errorf("a limit of %d: %+v, want the page of the store", limit, page)
		}
	}

	store.listed = ""
	for _, limit := range []int{-1, paging.MaxSize + 1} {
		if _, err := service.List(t.Context(), "payments", limit, ""); !errors.Is(err, domain.ErrInvalidListLimit) {
			t.Errorf("a limit of %d: %v, want %v", limit, err, domain.ErrInvalidListLimit)
		}
	}
	// A tenant that cannot have a topic. With a dot, its keys would look like the
	// ones of another tenant.
	var invalid *queuetopic.ValidationError
	if _, err := service.List(t.Context(), "payments.events", 0, ""); !errors.As(err, &invalid) || invalid.Field != "tenantId" {
		t.Errorf("an invalid tenant: %v", err)
	}
	if store.listed != "" {
		t.Errorf("the store was asked for %s", store.listed)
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
	if _, err := service.List(context.Background(), "payments", 0, ""); !errors.Is(err, want) {
		t.Fatalf("List() error = %v", err)
	}
	if err := service.Delete(context.Background(), "payments", "events"); !errors.Is(err, want) {
		t.Fatalf("Delete() error = %v", err)
	}
}

// What a policy says about the tasks of one concurrency key waits for the feature
// of that name, and for nothing else.
func TestKeyLimitsWaitForTheCluster(t *testing.T) {
	t.Parallel()
	pending := map[string]error{"keys": errors.New("no keys yet")}
	service := NewService(&fakeStore{}, nil, WithConcurrencyKeys(func() error { return pending["keys"] }))
	for name, tc := range map[string]struct {
		dispatch queuetopic.Dispatch
		waitsFor string
	}{
		"nothing":        {queuetopic.Dispatch{}, ""},
		"a rate":         {queuetopic.Dispatch{MaxDispatchPerSecond: 1, DispatchBurst: 2}, ""},
		"a limit":        {queuetopic.Dispatch{MaxInFlightPerKey: 2}, "keys"},
		"an order":       {queuetopic.Dispatch{Ordered: true}, "keys"},
		"rate and order": {queuetopic.Dispatch{MaxDispatchPerSecond: 1, Ordered: true}, "keys"},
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
	_, listErr := service.List(context.Background(), "payments", 0, "")
	deleteErr := service.Delete(context.Background(), "payments", "events")
	for _, err := range []error{upsertErr, getErr, listErr, deleteErr} {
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
