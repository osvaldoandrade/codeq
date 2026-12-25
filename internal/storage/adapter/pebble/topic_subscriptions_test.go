package pebble

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// subscriptionOf is a subscription of the topic "events" that asks for so many
// attempts.
func subscriptionOf(t *testing.T, tenant, name string, attempts int, at time.Time) queuetopic.Subscription {
	t.Helper()
	policy := testPolicy(1)
	policy.MaxAttempts = attempts
	sub, err := queuetopic.NewSubscription(tenant, "events", name, policy, nil, at)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func storeSubscription(t *testing.T, store *TopicStore, sub queuetopic.Subscription) {
	t.Helper()
	if _, _, err := store.UpsertSubscription(t.Context(), sub); err != nil {
		t.Fatalf("store %s: %v", sub.Command, err)
	}
}

// expectSubscriptions requires that a topic has the subscriptions with these names and
// no other.
func expectSubscriptions(t *testing.T, store *TopicStore, tenant, topic, want string) {
	t.Helper()
	page, err := store.Subscriptions(t.Context(), tenant, topic, 10, "")
	if err != nil || names(page.Subscriptions) != want || page.NextCursor != "" {
		t.Errorf("the subscriptions of %s of %s: %q and the cursor %q, %v; want %q", topic, tenant, names(page.Subscriptions), page.NextCursor, err, want)
	}
}

func names(subs []queuetopic.Subscription) string {
	return strings.Join(entryNames(subs, func(sub queuetopic.Subscription) string { return sub.Name }), " ")
}

func vacant(context.Context) error { return nil }

func TestSubscriptionLifecycle(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	store := NewTopicStore(db)

	first := subscriptionOf(t, "acme", "billing", 3, testNow)
	var noTopic *queuetopic.NotFoundError
	if _, _, err := store.UpsertSubscription(ctx, first); !errors.As(err, &noTopic) || noTopic.TopicID != "acme.events" {
		t.Fatalf("a subscription of no topic: %v", err)
	}
	if _, err := store.Subscriptions(ctx, "acme", "events", 10, ""); !errors.As(err, &noTopic) {
		t.Fatalf("the subscriptions of no topic: %v", err)
	}
	if _, err := store.Subscriptions(ctx, "acme", "events", 10, "x"); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Fatalf("the subscriptions of no topic behind a cursor that nobody was given: %v", err)
	}
	for _, tenant := range []string{"acme", "other"} {
		storeTopic(t, store, mustTopic(t, tenant, 1, testNow))
	}
	storeTopic(t, store, namedTopic(t, "acme", "events-eu", testPolicy(1)))
	expectSubscriptions(t, store, "acme", "events", "")

	stored, created, err := store.UpsertSubscription(ctx, first)
	if err != nil || !created || stored.Version != 1 || !stored.CreatedAt.Equal(testNow) {
		t.Fatalf("create: %+v created=%v err=%v", stored, created, err)
	}
	later := testNow.Add(time.Minute)
	stored, created, err = store.UpsertSubscription(ctx, subscriptionOf(t, "acme", "billing", 3, later))
	if err != nil || created || stored.Version != 1 || !stored.UpdatedAt.Equal(testNow) {
		t.Fatalf("the same again: %+v created=%v err=%v", stored, created, err)
	}
	stored, created, err = store.UpsertSubscription(ctx, subscriptionOf(t, "acme", "billing", 4, later))
	if err != nil || created || stored.Version != 2 || !stored.CreatedAt.Equal(testNow) || !stored.UpdatedAt.Equal(later) {
		t.Fatalf("a change: %+v created=%v err=%v", stored, created, err)
	}

	storeSubscription(t, store, subscriptionOf(t, "acme", "audit", 1, testNow))
	storeSubscription(t, store, subscriptionOf(t, "other", "search", 1, testNow))
	elsewhere, err := queuetopic.NewSubscription("acme", "events-eu", "archive", testPolicy(1), nil, testNow)
	if err != nil {
		t.Fatal(err)
	}
	storeSubscription(t, store, elsewhere)

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = Open(Options{Path: dir}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store = NewTopicStore(db)
	expectSubscriptions(t, store, "acme", "events", "audit billing")
	expectSubscriptions(t, store, "acme", "events-eu", "archive")
	expectSubscriptions(t, store, "other", "events", "search")
	page, err := store.Subscriptions(ctx, "acme", "events", 1, "")
	if err != nil || names(page.Subscriptions) != "audit" || page.NextCursor == "" {
		t.Fatalf("a page of one: %+v, %v", page, err)
	}
	if _, err := store.Subscriptions(ctx, "acme", "events-eu", 1, page.NextCursor); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Fatalf("the cursor of another topic: %v", err)
	}
	if got, err := store.GetSubscription(ctx, "acme", "events", "billing"); err != nil || got.Version != 2 || got.Policy.MaxAttempts != 4 {
		t.Fatalf("after a restart: %+v, %v", got, err)
	}

	for range 2 { // the second time there is nothing to delete
		if err := store.DeleteSubscription(ctx, "acme", "events", "billing", vacant); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	var missing *queuetopic.SubscriptionNotFoundError
	if _, err := store.GetSubscription(ctx, "acme", "events", "billing"); !errors.As(err, &missing) || missing.TopicID != "acme.events" || missing.Name != "billing" {
		t.Fatalf("after the deletion: %v", err)
	}
	expectSubscriptions(t, store, "acme", "events", "audit")
	if _, err := store.Subscriptions(ctx, "acme", "events:audit", 10, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("the subscriptions of a subscription: %v", err)
	}
}

// The queue of a subscription works under the policy of the subscription, from
// the moment it is stored to the moment it is deleted, also when somebody asked
// for the queue before.
func TestPolicyOfASubscription(t *testing.T) {
	db := openTestDB(t)
	db.SetPolicyDefaults(queuetopic.Policy{MaxAttempts: 5})
	db.SetPolicyEnforcement(func() bool { return true })
	store := NewTopicStore(db)
	db.SetTopicPolicyReader(store)
	storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
	expect := func(when string, hasPolicy bool, attempts int) {
		t.Helper()
		for _, cmd := range []domain.Command{"events:billing", "acme.events:billing"} {
			got, err := db.policyFor(t.Context(), cmd, "acme")
			if err != nil || got.hasTopic != hasPolicy || got.MaxAttempts != attempts {
				t.Errorf("%s: %s works under %+v, %v", when, cmd, got, err)
			}
		}
		for tenant, cmd := range map[string]domain.Command{"acme": "events:audit", "other": "events:billing", "": "events:billing"} {
			if got, err := db.policyFor(t.Context(), cmd, tenant); err != nil || got.hasTopic {
				t.Errorf("%s: %s of %q works under %+v, %v", when, cmd, tenant, got, err)
			}
		}
	}
	expect("before", false, 5)
	storeSubscription(t, store, subscriptionOf(t, "acme", "billing", 7, testNow))
	expect("stored", true, 7)
	storeSubscription(t, store, subscriptionOf(t, "acme", "billing", 8, testNow))
	expect("changed", true, 8)
	if err := store.DeleteSubscription(t.Context(), "acme", "events", "billing", vacant); err != nil {
		t.Fatal(err)
	}
	expect("deleted", false, 5)

	// The way of a follower: the state machine writes, the DB hears of it.
	storeSubscription(t, store, subscriptionOf(t, "acme", "billing", 7, testNow))
	body, err := db.Get(subscriptionKey("acme", "events", "billing"))
	if err != nil {
		t.Fatal(err)
	}
	raftWrite(t, db, func(b *pebbledb.Batch) error { return b.Delete(subscriptionKey("acme", "events", "billing"), nil) })
	expect("deleted by the leader", false, 5)
	raftWrite(t, db, func(b *pebbledb.Batch) error { return b.Set(subscriptionKey("acme", "events", "billing"), body, nil) })
	expect("stored by the leader", true, 7)
	raftWrite(t, db, func(b *pebbledb.Batch) error { return b.DeleteRange(subscriptionKeysStart, subscriptionKeysEnd, nil) })
	expect("deleted as a range", false, 5)
}

func TestTopicWithSubscriptionsStays(t *testing.T) {
	ctx := t.Context()
	db, err := Open(Options{Path: t.TempDir(), FsyncOnCommit: true}) // which absolute expiry needs
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewTopicStore(db)
	storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
	storeSubscription(t, store, subscriptionOf(t, "acme", "billing", 3, testNow))
	absolute := testPolicy(1)
	absolute.AbsoluteExpiry, absolute.RetentionSeconds = true, 3600

	var subscribed *queuetopic.SubscribedError
	if err := store.Delete(ctx, "acme", "events"); !errors.As(err, &subscribed) || subscribed.TopicID != "acme.events" {
		t.Fatalf("delete with a subscription: %v", err)
	}
	if _, _, _, err := store.Upsert(ctx, namedTopic(t, "acme", "events", absolute)); !errors.As(err, &subscribed) {
		t.Fatalf("absolute expiry with a subscription: %v", err)
	}
	if topic, err := store.Get(ctx, "acme", "events"); err != nil || topic.Version != 1 {
		t.Fatalf("the topic is now %+v, %v", topic, err)
	}
	storeTopic(t, store, mustTopic(t, "acme", 2, testNow)) // every other change

	if err := store.DeleteSubscription(ctx, "acme", "events", "billing", vacant); err != nil {
		t.Fatal(err)
	}
	storeTopic(t, store, namedTopic(t, "acme", "events", absolute))
	var refused *queuetopic.ValidationError
	if _, _, err := store.UpsertSubscription(ctx, subscriptionOf(t, "acme", "billing", 3, testNow)); !errors.As(err, &refused) || refused.Field != "topicName" {
		t.Fatalf("a subscription of a topic with absolute expiry: %v", err)
	}
	storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
	if err := store.Delete(ctx, "acme", "events"); err != nil {
		t.Fatalf("delete without a subscription: %v", err)
	}
}

// The limit is one of a topic: a topic with a name that starts alike, and a tenant
// with more topics, have room of their own. TestCatalogQuota has the rest.
func TestEveryTopicHasItsOwnLimitOfSubscriptions(t *testing.T) {
	store := NewTopicStore(openTestDB(t))
	store.SetLimits(limits.Limits{MaxSubscriptionsPerTopic: 1})
	for _, topic := range []string{"events", "events-2", "event"} {
		storeTopic(t, store, namedTopic(t, "acme", topic, testPolicy(1)))
		for i, want := range []error{nil, domain.ErrQuotaExceeded} {
			sub, err := queuetopic.NewSubscription("acme", topic, fmt.Sprintf("s-%d", i), testPolicy(1), nil, testNow)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.UpsertSubscription(t.Context(), sub); !errors.Is(err, want) {
				t.Errorf("%s: %v, want %v", sub.Command, err, want)
			}
		}
	}
}

// What vacate finds in the queue decides, and nobody asks it about a
// subscription that does not exist.
func TestDeleteSubscriptionAsksFirst(t *testing.T) {
	store := NewTopicStore(openTestDB(t))
	storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
	storeSubscription(t, store, subscriptionOf(t, "acme", "billing", 3, testNow))
	waiting := errors.New("tasks wait")
	if err := store.DeleteSubscription(t.Context(), "acme", "events", "billing", func(context.Context) error { return waiting }); !errors.Is(err, waiting) {
		t.Fatalf("error = %v", err)
	}
	if _, err := store.GetSubscription(t.Context(), "acme", "events", "billing"); err != nil {
		t.Fatalf("the subscription went although tasks wait: %v", err)
	}
	if err := store.DeleteSubscription(t.Context(), "acme", "events", "audit", func(context.Context) error {
		t.Error("asked about a subscription that does not exist")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSubscriptionsNeedTheLeader(t *testing.T) {
	db := newMemoryDB()
	store := &TopicStore{db: db}
	storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
	sub := subscriptionOf(t, "acme", "billing", 3, testNow)
	storeSubscription(t, store, sub)
	writes := db.setCalls
	hint := &testLeaderError{url: "http://leader:8080"}
	db.gateErr = hint
	if _, _, err := store.UpsertSubscription(t.Context(), sub); !errors.Is(err, hint) {
		t.Errorf("a follower confirms a subscription: %v", err)
	}
	for _, name := range []string{"billing", "audit"} {
		if err := store.DeleteSubscription(t.Context(), "acme", "events", name, vacant); !errors.Is(err, hint) {
			t.Errorf("a follower deletes %s: %v", name, err)
		}
	}
	if db.setCalls != writes || db.deleteCalls != 0 {
		t.Fatalf("a follower wrote: %d and %d", db.setCalls-writes, db.deleteCalls)
	}
}

// The tasks of a queue lie in every shard, and what a follower holds of one may be
// old. So nobody but the leader of all shards calls a queue empty.
func TestDeleteSubscriptionNeedsTheLeadOfEveryShard(t *testing.T) {
	catalog, other := newVoter(t, &replicatedLog{}), newVoter(t, &replicatedLog{})
	catalog.lead(1)
	store := NewTopicStore(catalog.db, other.db)
	storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
	storeSubscription(t, store, subscriptionOf(t, "acme", "billing", 3, testNow))
	asked := 0
	remove := func() error {
		return store.DeleteSubscription(context.Background(), "acme", "events", "billing", func(context.Context) error { asked++; return nil })
	}
	if err := remove(); !isNotLeader(err) || asked != 0 {
		t.Fatalf("another node leads a shard: %v, asked %d times", err, asked)
	}

	// The lead of the shard is lost while the deletion waits for a publish.
	other.lead(1)
	publishing := store.publishing.of("acme", "events")
	publishing.RLock()
	done := make(chan error, 1)
	go func() { done <- remove() }()
	wait.Until(t, wait.DefaultTimeout, "the deletion waits", func() bool {
		if publishing.TryRLock() {
			publishing.RUnlock()
			return false
		}
		return true
	})
	other.repl.leading.Store(false)
	publishing.RUnlock()
	if err := <-done; !isNotLeader(err) || asked != 0 {
		t.Fatalf("another node has taken over a shard: %v, asked %d times", err, asked)
	}

	other.lead(2)
	if err := remove(); err != nil || asked != 1 {
		t.Fatalf("this node leads every shard: %v, asked %d times", err, asked)
	}
	expectSubscriptions(t, store, "acme", "events", "")
}

func TestSubscriptionFaults(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	key := string(subscriptionKey("acme", "events", "billing"))
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		damage func(*memoryDB)
		// what fails: put, get, list, del, policy, topic (its deletion)
		fails []string
	}{
		{"an ended request", ended, func(*memoryDB) {}, []string{"put", "get", "list", "del", "policy", "topic"}},
		{"a read fault", nil, func(db *memoryDB) { db.getErr = errors.New("read fault") }, []string{"put", "get", "list", "del", "policy", "topic"}},
		{"a write fault", nil, func(db *memoryDB) { db.setErr = errors.New("write fault") }, []string{"put"}},
		{"a deletion fault", nil, func(db *memoryDB) { db.deleteErr = errors.New("deletion fault") }, []string{"del"}},
		{"a broken record", nil, func(db *memoryDB) { db.data[key] = []byte(`{`) }, []string{"put", "get", "list", "del", "policy", "topic"}},
		{"the record of another tenant", nil, func(db *memoryDB) {
			db.data[key] = []byte(strings.ReplaceAll(string(db.data[key]), `"tenantId":"acme"`, `"tenantId":"other"`))
		}, []string{"put", "get", "list", "del", "policy", "topic"}},
		{"a record with another command", nil, func(db *memoryDB) {
			db.data[key] = []byte(strings.ReplaceAll(string(db.data[key]), `"events:billing"`, `"events:audit"`))
		}, []string{"put", "get", "list", "del", "policy", "topic"}},
	} {
		for _, call := range []struct {
			name string
			run  func(context.Context, *TopicStore) error
		}{
			{"put", func(ctx context.Context, s *TopicStore) error {
				_, _, err := s.UpsertSubscription(ctx, subscriptionOf(t, "acme", "billing", 9, testNow))
				return err
			}},
			{"get", func(ctx context.Context, s *TopicStore) error {
				_, err := s.GetSubscription(ctx, "acme", "events", "billing")
				return err
			}},
			{"list", func(ctx context.Context, s *TopicStore) error {
				_, err := s.Subscriptions(ctx, "acme", "events", 10, "")
				return err
			}},
			{"del", func(ctx context.Context, s *TopicStore) error {
				return s.DeleteSubscription(ctx, "acme", "events", "billing", vacant)
			}},
			{"policy", func(ctx context.Context, s *TopicStore) error {
				_, err := s.Get(ctx, "acme", "events:billing")
				return err
			}},
			{"topic", func(ctx context.Context, s *TopicStore) error {
				var subscribed *queuetopic.SubscribedError
				if err := s.Delete(ctx, "acme", "events"); !errors.As(err, &subscribed) {
					return err
				}
				return nil
			}},
		} {
			db := newMemoryDB()
			store := &TopicStore{db: db}
			storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
			storeSubscription(t, store, subscriptionOf(t, "acme", "billing", 3, testNow))
			tc.damage(db)
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			if err, want := call.run(ctx, store), slices.Contains(tc.fails, call.name); (err != nil) != want {
				t.Errorf("%s: %s = %v, want an error: %v", tc.name, call.name, err, want)
			}
		}
	}
	if _, _, err := (&TopicStore{db: newMemoryDB()}).UpsertSubscription(t.Context(), queuetopic.Subscription{TenantID: "acme", TopicName: "events", Name: "a:b"}); err == nil {
		t.Error("a name with the separator was stored")
	}
}
