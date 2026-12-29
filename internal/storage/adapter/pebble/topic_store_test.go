package pebble

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

var testNow = time.Date(2026, time.July, 20, 12, 0, 0, 0, time.UTC)

func TestTopicStoreLifecycleRestartAndTenantIsolation(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store := NewTopicStore(db)
	desired := mustTopic(t, "acme", 20, testNow)

	created, wasCreated, changed, err := store.Upsert(context.Background(), desired)
	if err != nil || !wasCreated || changed || created.Version != 1 {
		t.Fatalf("create = %#v created=%v changed=%v err=%v", created, wasCreated, changed, err)
	}
	replayed, wasCreated, changed, err := store.Upsert(context.Background(), desired)
	if err != nil || wasCreated || changed || replayed.Version != 1 || !replayed.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("replay = %#v created=%v changed=%v err=%v", replayed, wasCreated, changed, err)
	}

	updatedDesired := mustTopic(t, "acme", 40, testNow.Add(time.Minute))
	updated, wasCreated, changed, err := store.Upsert(context.Background(), updatedDesired)
	if err != nil || wasCreated || !changed || updated.Version != 2 || !updated.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("update = %#v created=%v changed=%v err=%v", updated, wasCreated, changed, err)
	}

	other := mustTopic(t, "other", 7, testNow)
	if _, _, _, err := store.Upsert(context.Background(), other); err != nil {
		t.Fatalf("other tenant create: %v", err)
	}
	if got, err := store.Get(context.Background(), "other", "events"); err != nil || got.TopicID != "other.events" {
		t.Fatalf("other tenant get = %#v err=%v", got, err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close before restart: %v", err)
	}
	db, err = Open(Options{Path: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	store = NewTopicStore(db)
	restarted, err := store.Get(context.Background(), "acme", "events")
	if err != nil || restarted.Version != 2 || restarted.Policy.MaxConsumers != 40 {
		t.Fatalf("after restart = %#v err=%v", restarted, err)
	}
	if err := store.Delete(context.Background(), "acme", "events"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := store.Delete(context.Background(), "acme", "events"); err != nil {
		t.Fatalf("idempotent delete: %v", err)
	}
	if _, err := store.Get(context.Background(), "acme", "events"); !isNotFound(err) {
		t.Fatalf("get deleted error = %v", err)
	}
	if got, err := store.Get(context.Background(), "other", "events"); err != nil || got.TopicID != "other.events" {
		t.Fatalf("tenant isolation after delete = %#v err=%v", got, err)
	}
}

func TestTopicStoreRejectsFollowerBeforeReplayOrDelete(t *testing.T) {
	hint := &testLeaderError{url: "http://leader:8080"}
	db := newMemoryDB()
	store := &TopicStore{db: db}
	desired := mustTopic(t, "acme", 20, testNow)
	if _, _, _, err := store.Upsert(context.Background(), desired); err != nil {
		t.Fatalf("seed: %v", err)
	}
	db.gateErr = hint

	if _, _, _, err := store.Upsert(context.Background(), desired); !errors.Is(err, hint) {
		t.Fatalf("follower replay error = %v", err)
	}
	if err := store.Delete(context.Background(), "acme", "events"); !errors.Is(err, hint) {
		t.Fatalf("follower delete error = %v", err)
	}
	if db.setCalls != 1 || db.deleteCalls != 0 {
		t.Fatalf("follower reached writes: set=%d delete=%d", db.setCalls, db.deleteCalls)
	}
}

func TestTopicStoreConcurrentUpdatesAreSerialized(t *testing.T) {
	db := newMemoryDB()
	store := &TopicStore{db: db}
	if _, _, _, err := store.Upsert(context.Background(), mustTopic(t, "acme", 1, testNow)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	const updates = 32
	errCh := make(chan error, updates)
	var wg sync.WaitGroup
	for i := range updates {
		wg.Add(1)
		go func(maxConsumers int) {
			defer wg.Done()
			desired, err := queuetopic.New("acme", "events", testPolicy(maxConsumers), testNow.Add(time.Duration(maxConsumers)*time.Second))
			if err != nil {
				errCh <- err
				return
			}
			_, _, _, err = store.Upsert(context.Background(), desired)
			errCh <- err
		}(i + 2)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent update: %v", err)
		}
	}
	got, err := store.Get(context.Background(), "acme", "events")
	if err != nil || got.Version != updates+1 {
		t.Fatalf("final topic = %#v err=%v", got, err)
	}
}

func TestTopicStoreContextCorruptionAndFaults(t *testing.T) {
	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		store := &TopicStore{db: newMemoryDB()}
		if _, _, _, err := store.Upsert(ctx, mustTopic(t, "acme", 1, testNow)); !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("stored identity mismatch", func(t *testing.T) {
		db := newMemoryDB()
		db.data[string(topicKey("acme.events"))] = []byte(`{"topicId":"other.events","tenantId":"other","topicName":"events"}`)
		store := &TopicStore{db: db}
		if _, err := store.Get(context.Background(), "acme", "events"); err == nil {
			t.Fatal("expected identity error")
		}
	})

	for _, tc := range []struct {
		name string
		set  func(*memoryDB)
		run  func(*TopicStore) error
	}{
		{name: "read", set: func(db *memoryDB) { db.getErr = errors.New("read fault") }, run: func(s *TopicStore) error {
			_, err := s.Get(context.Background(), "acme", "events")
			return err
		}},
		{name: "write", set: func(db *memoryDB) { db.setErr = errors.New("write fault") }, run: func(s *TopicStore) error {
			_, _, _, err := s.Upsert(context.Background(), mustTopic(t, "acme", 1, testNow))
			return err
		}},
		{name: "delete", set: func(db *memoryDB) { db.deleteErr = errors.New("delete fault") }, run: func(s *TopicStore) error {
			return s.Delete(context.Background(), "acme", "events")
		}},
	} {
		t.Run(tc.name+" fault", func(t *testing.T) {
			db := newMemoryDB()
			tc.set(db)
			if err := tc.run(&TopicStore{db: db}); err == nil {
				t.Fatal("expected backend error")
			}
		})
	}
}

func mustTopic(t *testing.T, tenantID string, maxConsumers int, now time.Time) queuetopic.Topic {
	t.Helper()
	topic, err := queuetopic.New(tenantID, "events", testPolicy(maxConsumers), now)
	if err != nil {
		t.Fatalf("new topic: %v", err)
	}
	return topic
}

func testPolicy(maxConsumers int) queuetopic.Policy {
	return queuetopic.Policy{PriorityTiers: []int{0, 3}, MaxAttempts: 5, DeadLetterTopicRef: "events-dlq", MaxConsumers: maxConsumers}
}

func isNotFound(err error) bool {
	var target *queuetopic.NotFoundError
	return errors.As(err, &target)
}

type testLeaderError struct{ url string }

func (e *testLeaderError) Error() string          { return "not leader" }
func (e *testLeaderError) LeaderHTTPAddr() string { return e.url }

type memoryDB struct {
	mu          sync.Mutex
	data        map[string][]byte
	gateErr     error
	getErr      error
	iterErr     error
	setErr      error
	deleteErr   error
	setCalls    int
	deleteCalls int
}

func newMemoryDB() *memoryDB { return &memoryDB{data: make(map[string][]byte)} }

func (db *memoryDB) RequireCurrentLeader(context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.gateErr
}

func (db *memoryDB) Get(key []byte) ([]byte, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.getErr != nil {
		return nil, db.getErr
	}
	value, ok := db.data[string(key)]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), value...), nil
}

func (db *memoryDB) Set(key, value []byte) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.setCalls++
	if db.setErr != nil {
		return db.setErr
	}
	db.data[string(key)] = append([]byte(nil), value...)
	return nil
}

// Iter copies the records into a store that keeps them in order.
func (db *memoryDB) Iter(lower, upper []byte) (*pebbledb.Iterator, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := cmp.Or(db.iterErr, db.getErr); err != nil {
		return nil, err
	}
	ordered, err := pebbledb.Open("", &pebbledb.Options{FS: vfs.NewMem()})
	if err != nil {
		return nil, err
	}
	for key, value := range db.data {
		if err := ordered.Set([]byte(key), value, pebbledb.NoSync); err != nil {
			return nil, err
		}
	}
	return ordered.NewIter(&pebbledb.IterOptions{LowerBound: lower, UpperBound: upper})
}

func (db *memoryDB) Delete(key []byte) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.deleteCalls++
	if db.deleteErr != nil {
		return db.deleteErr
	}
	delete(db.data, string(key))
	return nil
}

func (db *memoryDB) SetAudited(_ context.Context, key, value []byte) error { return db.Set(key, value) }

func (db *memoryDB) DeleteAudited(_ context.Context, key []byte) error { return db.Delete(key) }

var (
	_ database = (*memoryDB)(nil)
	_ error    = (*testLeaderError)(nil)
)

// refusedTopic returns the message of a refused deadLetterTopicRef.
func refusedTopic(t *testing.T, err error) string {
	t.Helper()
	refused, ok := errors.AsType[*queuetopic.ValidationError](err)
	if !ok || refused.Field != "deadLetterTopicRef" {
		t.Fatalf("error = %v, want one about deadLetterTopicRef", err)
	}
	return refused.Message
}

// TestDeadLetterTopicsCanBeStoredInAnyOrder: a topic may name one that does not
// exist yet. Whichever topic would close a circle is refused, when it is created
// and when it is changed, and stays as it was.
func TestDeadLetterTopicsCanBeStoredInAnyOrder(t *testing.T) {
	ctx := context.Background()
	refs := map[string]string{"orders": "orders-dlq", "orders-dlq": "archive", "archive": "orders"}
	to := func(name, ref string) queuetopic.Topic {
		return namedTopic(t, "acme", name, queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: ref})
	}
	for _, order := range [][]string{
		{"orders", "orders-dlq", "archive"},
		{"orders", "archive", "orders-dlq"},
		{"orders-dlq", "orders", "archive"},
		{"orders-dlq", "archive", "orders"},
		{"archive", "orders", "orders-dlq"},
		{"archive", "orders-dlq", "orders"},
	} {
		store := &TopicStore{db: newMemoryDB(), enforced: func() bool { return true }}
		storeTopic(t, store, to(order[0], refs[order[0]]))
		storeTopic(t, store, to(order[1], refs[order[1]]))
		// The same names of another tenant are other topics.
		storeTopic(t, store, namedTopic(t, "other", order[2], queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: refs[order[2]]}))
		last := order[2]
		way := "leads back to this topic: " + refs[last] + ", " + refs[refs[last]] + ", " + last
		if _, _, _, err := store.Upsert(ctx, to(last, refs[last])); refusedTopic(t, err) != way {
			t.Errorf("%q: creating %s: %v, want %q", order, last, err, way)
		}
		if _, err := store.Get(ctx, "acme", last); !isNotFound(err) {
			t.Errorf("%q: the refused topic %s: %v", order, last, err)
		}
		storeTopic(t, store, to(last, ""))
		if _, _, _, err := store.Upsert(ctx, to(last, refs[last])); refusedTopic(t, err) != way {
			t.Errorf("%q: changing %s: %v, want %q", order, last, err, way)
		}
		if got, err := store.Get(ctx, "acme", last); err != nil || got.Version != 1 || got.Policy.DeadLetterTopicRef != "" {
			t.Errorf("%q: after the refused change %s is %+v, %v", order, last, got, err)
		}
	}
}

// TestAStoredCircleIsConfirmed: a release before v0.7.0 stored it, and a
// controller that repeats what is stored is not told that it is wrong. A change
// has to open the circle.
func TestAStoredCircleIsConfirmed(t *testing.T) {
	ctx := context.Background()
	enforced := false
	store := &TopicStore{db: newMemoryDB(), enforced: func() bool { return enforced }}
	policy := func(attempts int, ref string) queuetopic.Policy {
		return queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: attempts, DeadLetterTopicRef: ref}
	}
	storeTopic(t, store, namedTopic(t, "acme", "orders", policy(1, "orders-dlq")))
	storeTopic(t, store, namedTopic(t, "acme", "orders-dlq", policy(1, "orders")))
	enforced = true
	if got, created, changed, err := store.Upsert(ctx, namedTopic(t, "acme", "orders", policy(1, "orders-dlq"))); err != nil || created || changed || got.Version != 1 {
		t.Errorf("the stored policy again: %+v created=%v changed=%v %v", got, created, changed, err)
	}
	if _, _, _, err := store.Upsert(ctx, namedTopic(t, "acme", "orders", policy(2, "orders-dlq"))); refusedTopic(t, err) == "" {
		t.Error("a change left the circle closed")
	}
	storeTopic(t, store, namedTopic(t, "acme", "orders-dlq", policy(1, "")))
	storeTopic(t, store, namedTopic(t, "acme", "orders", policy(2, "orders-dlq")))
}

// TestAbsoluteTopicsMayNameAnyTopic, because their dead letters stay with them.
func TestAbsoluteTopicsMayNameAnyTopic(t *testing.T) {
	store := &TopicStore{db: newMemoryDB(), enforced: func() bool { return true }, durable: func() bool { return true }}
	storeTopic(t, store, namedTopic(t, "acme", "logs-dlq", queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: "logs"}))
	storeTopic(t, store, namedTopic(t, "acme", "logs", queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: "logs-dlq", RetentionSeconds: 60, AbsoluteExpiry: true}))
}
