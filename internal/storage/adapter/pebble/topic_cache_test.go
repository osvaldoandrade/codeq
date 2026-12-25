package pebble

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// countedCatalog is a catalog database that counts its reads.
type countedCatalog struct {
	*memoryDB
	reads int
	// beforeAnswer runs once, after the next read and before its caller has
	// the value.
	beforeAnswer func()
}

func (db *countedCatalog) Get(key []byte) ([]byte, error) {
	db.reads++
	value, err := db.memoryDB.Get(key)
	if run := db.beforeAnswer; run != nil {
		db.beforeAnswer = nil
		run()
	}
	return value, err
}

func cachedCatalog() (*countedCatalog, *TopicStore) {
	db := &countedCatalog{memoryDB: newMemoryDB()}
	return db, &TopicStore{db: db, cache: newTopicCache()}
}

func namedTopic(t *testing.T, tenant, name string, policy queuetopic.Policy) queuetopic.Topic {
	t.Helper()
	topic, err := queuetopic.New(tenant, name, policy, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return topic
}

func storeTopic(t *testing.T, store *TopicStore, topic queuetopic.Topic) {
	t.Helper()
	if _, _, _, err := store.Upsert(context.Background(), topic); err != nil {
		t.Fatalf("store %s: %v", topic.TopicID, err)
	}
}

// version returns the version Get answers for a topic, or 0 for none.
func version(t *testing.T, store *TopicStore, tenant, name string) int64 {
	t.Helper()
	topic, err := store.Get(context.Background(), tenant, name)
	if missing, ok := errors.AsType[*queuetopic.NotFoundError](err); ok {
		if missing.TopicID != tenant+"."+name {
			t.Fatalf("%s.%s is missing as %q", tenant, name, missing.TopicID)
		}
		return 0
	}
	if err != nil {
		t.Fatalf("get %s.%s: %v", tenant, name, err)
	}
	return topic.Version
}

func TestTopicIsReadFromTheStoreOnce(t *testing.T) {
	db, store := cachedCatalog()
	storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
	for _, tc := range []struct {
		name string
		want int64
	}{{"events", 1}, {"no-topic", 0}} {
		before := db.reads
		for range 3 {
			if got := version(t, store, "acme", tc.name); got != tc.want {
				t.Fatalf("%s: version %d, want %d", tc.name, got, tc.want)
			}
		}
		if reads := db.reads - before; reads != 1 {
			t.Errorf("%s: %d reads of the store for three questions", tc.name, reads)
		}
	}
}

func TestTopicWriteIsSeenByTheNextGet(t *testing.T) {
	_, store := cachedCatalog()
	steps := []struct {
		name  string
		write func() error
		want  int64
	}{
		{"nothing stored", func() error { return nil }, 0},
		{"create", func() error { storeTopic(t, store, mustTopic(t, "acme", 1, testNow)); return nil }, 1},
		{"update", func() error { storeTopic(t, store, mustTopic(t, "acme", 2, testNow)); return nil }, 2},
		{"delete", func() error { return store.Delete(context.Background(), "acme", "events") }, 0},
		{"create again", func() error { storeTopic(t, store, mustTopic(t, "acme", 3, testNow)); return nil }, 1},
	}
	for _, step := range steps {
		if err := step.write(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := version(t, store, "acme", "events"); got != step.want {
			t.Fatalf("after %s: version %d, want %d", step.name, got, step.want)
		}
	}
}

// A reader that went to the store before a write must not leave what it found
// there for the readers after the write.
func TestTopicReadBeforeAWriteIsNotKept(t *testing.T) {
	for _, stored := range []bool{true, false} {
		db, store := cachedCatalog()
		want := int64(1)
		if stored {
			storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
			want = 2
		}
		db.beforeAnswer = func() { storeTopic(t, store, mustTopic(t, "acme", 2, testNow)) }
		if got := version(t, store, "acme", "events"); got != want-1 {
			t.Fatalf("stored=%v: the read answered version %d; the test needs the one before the write", stored, got)
		}
		if got := version(t, store, "acme", "events"); got != want {
			t.Errorf("stored=%v: version %d after the write, want %d", stored, got, want)
		}
	}
}

func TestTopicStoreErrorsAreNotRemembered(t *testing.T) {
	db, store := cachedCatalog()
	storeTopic(t, store, mustTopic(t, "acme", 1, testNow))
	db.getErr = errors.New("read fault")
	if _, err := store.Get(context.Background(), "acme", "events"); !errors.Is(err, db.getErr) {
		t.Fatalf("error = %v", err)
	}
	db.getErr = nil
	if got := version(t, store, "acme", "events"); got != 1 {
		t.Fatalf("version %d once the store answers again", got)
	}
	// A write that fails may still have reached the store.
	db.setErr = errors.New("write fault")
	if _, _, _, err := store.Upsert(context.Background(), mustTopic(t, "acme", 2, testNow)); err == nil {
		t.Fatal("the failed write was not reported")
	}
	before := db.reads
	if version(t, store, "acme", "events"); db.reads == before {
		t.Error("the topic of a failed write was answered from memory")
	}
}

func TestTopicCacheIsBounded(t *testing.T) {
	cache := newTopicCache()
	cache.limit = 4
	for i := range 20 {
		name := topicName{tenant: "acme", name: fmt.Sprintf("queue-%d", i)}
		_, writes, _ := cache.get(name)
		cache.keep(name, catalogEntry{}, writes)
		if _, _, found := cache.get(name); !found {
			t.Fatalf("%s was not kept", name.name)
		}
		if len(cache.entries) > cache.limit {
			t.Fatalf("%d entries, limit %d", len(cache.entries), cache.limit)
		}
	}
}

// raftWrite writes to the store as the state machine of a follower does: not
// through the DB, which only hears of it afterwards.
func raftWrite(t *testing.T, db *DB, fill func(b *pebbledb.Batch) error) {
	t.Helper()
	b := db.Raw().NewBatch()
	defer b.Close()
	if err := fill(b); err != nil {
		t.Fatal(err)
	}
	repr := bytes.Clone(b.Repr())
	if err := b.Commit(pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
	db.NoteApplied(repr)
}

func TestNoteAppliedForgetsWhatWasWritten(t *testing.T) {
	db := openTestDB(t)
	store := NewTopicStore(db)
	events, other := topicName{"acme", "events"}, topicName{"acme", "other"}
	body := func(maxConsumers, version int) []byte {
		return fmt.Appendf(nil, `{"topicId":"acme.events","tenantId":"acme","topicName":"events","version":%d,"policy":{"maxConsumers":%d}}`, version, maxConsumers)
	}
	key := topicKey("acme.events")
	set := func(b *pebbledb.Batch) error { return b.Set(key, body(1, 7), nil) }
	// remember makes the store answer both names from memory.
	remember := func() {
		raftWrite(t, db, set)
		version(t, store, "acme", "events")
		version(t, store, "acme", "other")
	}
	for _, tc := range []struct {
		name string
		fill func(b *pebbledb.Batch) error
		want int64
		// keptOther and keptEvents say what is still in memory afterwards.
		keptEvents, keptOther bool
	}{
		{"a topic among other writes", func(b *pebbledb.Batch) error {
			return errors.Join(b.Set(KeyTask("t1"), []byte(`{}`), nil), b.Set(key, body(1, 8), nil), b.Delete(KeyTask("t1"), nil))
		}, 8, false, true},
		{"the deletion of a topic", func(b *pebbledb.Batch) error { return b.Delete(key, nil) }, 0, false, true},
		{"another topic", func(b *pebbledb.Batch) error { return b.Set(topicKey("acme.others"), []byte(`{}`), nil) }, 7, true, true},
		{"a task that mentions the key", func(b *pebbledb.Batch) error { return b.Set(KeyTask("t1"), key, nil) }, 7, true, true},
		{"the deletion of the whole state", func(b *pebbledb.Batch) error { return b.DeleteRange([]byte("codeq/"), []byte("codeq0"), nil) }, 0, false, false},
		{"the deletion of a range with the topic", func(b *pebbledb.Batch) error { return b.DeleteRange(key, topicKey("acme.f"), nil) }, 0, false, false},
		{"the deletion of a range before the topics", func(b *pebbledb.Batch) error {
			return b.DeleteRange([]byte("codeq/a"), topicKeysStart, nil)
		}, 7, true, true},
		{"the deletion of a range after the topics", func(b *pebbledb.Batch) error { return b.DeleteRange(topicKeysEnd, []byte("codeq/b"), nil) }, 7, true, true},
	} {
		remember()
		raftWrite(t, db, tc.fill)
		_, _, keptEvents := store.cache.get(events)
		_, _, keptOther := store.cache.get(other)
		if keptEvents != tc.keptEvents || keptOther != tc.keptOther {
			t.Errorf("%s: in memory: events=%v other=%v, want %v and %v", tc.name, keptEvents, keptOther, tc.keptEvents, tc.keptOther)
		}
		if got := version(t, store, "acme", "events"); got != tc.want {
			t.Errorf("%s: version %d, want %d", tc.name, got, tc.want)
		}
	}
	for name, repr := range map[string][]byte{"a replaced state": nil, "writes that cannot be read": append(make([]byte, 12), 0xff, 0xff)} {
		remember()
		db.NoteApplied(repr)
		if n := len(store.cache.entries); n != 0 {
			t.Errorf("%s: %d entries in memory", name, n)
		}
	}
}

// Two catalogs over one store share the cache that hears of its writes, and a
// shard without a catalog has none.
func TestNoteAppliedReachesEveryCatalogOfTheStore(t *testing.T) {
	db := openTestDB(t)
	db.NoteApplied(nil)
	if db.topics.Load() != nil {
		t.Fatal("a shard without a catalog keeps a cache")
	}
	first, second := NewTopicStore(db), NewTopicStore(db)
	storeTopic(t, first, mustTopic(t, "acme", 1, testNow))
	version(t, second, "acme", "events")
	storeTopic(t, first, mustTopic(t, "acme", 2, testNow))
	if got := version(t, second, "acme", "events"); got != 2 {
		t.Fatalf("version %d in the second catalog, want 2", got)
	}
}

// The voters of this harness do not report what they apply, so the new leader
// remembers a topic that is no longer in its store. Its first gate clears it.
func TestNewLeaderForgetsTheTopicsItRemembers(t *testing.T) {
	f := newFailover(t)
	storeTopic(t, f.before.topics, mustTopic(t, gateTenant, 1, testNow))
	f.share(t)
	if got := version(t, f.after.topics, gateTenant, "events"); got != 1 {
		t.Fatalf("the follower holds version %d", got)
	}
	storeTopic(t, f.before.topics, mustTopic(t, gateTenant, 2, testNow))
	f.share(t)
	if got := version(t, f.after.topics, gateTenant, "events"); got != 1 {
		t.Fatalf("the follower answers version %d; the test needs an outdated entry", got)
	}
	f.elect()
	if err := f.after.db.RequireCurrentLeader(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := version(t, f.after.topics, gateTenant, "events"); got != 2 {
		t.Fatalf("the new leader works under version %d, want 2", got)
	}
}

func TestPolicyFor(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	db.SetPolicyDefaults(queuetopic.Policy{MaxAttempts: 5, RetentionSeconds: queuetopic.DefaultRetentionSeconds})
	if got, err := db.policyFor(ctx, "events", "acme"); err != nil || got.hasTopic || got.MaxAttempts != 5 {
		t.Fatalf("without a catalog: %+v err=%v", got, err)
	}
	store := NewTopicStore(db)
	db.SetTopicPolicyReader(store)
	storeTopic(t, store, namedTopic(t, "acme", "events", queuetopic.Policy{PriorityTiers: []int{3}, MaxAttempts: 10, DeadLetterTopicRef: "events-dlq"}))
	storeTopic(t, store, namedTopic(t, "acme", "short", queuetopic.Policy{PriorityTiers: []int{3}, MaxAttempts: 1, DeadLetterTopicRef: "events-dlq", RetentionSeconds: 60}))
	for _, tc := range []struct {
		tenant      string
		cmd         domain.Command
		hasTopic    bool
		maxAttempts int
		retention   int
	}{
		{"acme", "events", true, 10, 86400},
		{"acme", "acme.events", true, 10, 86400},
		{"acme", "short", true, 1, 60},
		{"acme", "ordinary", false, 5, 86400},
		{"acme", "acme.", false, 5, 86400},
		{"other", "events", false, 5, 86400},
		{"", "events", false, 5, 86400},
	} {
		got, err := db.policyFor(ctx, tc.cmd, tc.tenant)
		if err != nil || got.hasTopic != tc.hasTopic || got.MaxAttempts != tc.maxAttempts || got.RetentionSeconds != tc.retention {
			t.Errorf("%s of %q: %+v err=%v", tc.cmd, tc.tenant, got, err)
		}
	}
}

func TestPolicyForReportsWhatTheCatalogCannotAnswer(t *testing.T) {
	db := openTestDB(t)
	fault := errors.New("read fault")
	db.SetTopicPolicyReader(expiryPolicyReader(func(context.Context, string, string) (queuetopic.Topic, error) { return queuetopic.Topic{}, fault }))
	if _, err := db.policyFor(context.Background(), "events", "acme"); !errors.Is(err, fault) {
		t.Fatalf("error = %v", err)
	}
	db.SetTopicPolicyReader(expiryPolicyReader(func(context.Context, string, string) (queuetopic.Topic, error) {
		return queuetopic.Topic{TenantID: "other", TopicName: "events"}, nil
	}))
	if _, err := db.policyFor(context.Background(), "events", "acme"); err == nil {
		t.Fatal("the topic of another tenant was taken for the policy")
	}
}

// BenchmarkPolicyFor measures what a create or a claim pays to know the policy
// of its queue, with a topic and without one.
func BenchmarkPolicyFor(b *testing.B) {
	db, err := Open(Options{Path: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	store := NewTopicStore(db)
	db.SetTopicPolicyReader(store)
	topic, err := queuetopic.New("acme", "events", testPolicy(1), time.Now())
	if err != nil {
		b.Fatal(err)
	}
	if _, _, _, err := store.Upsert(context.Background(), topic); err != nil {
		b.Fatal(err)
	}
	for _, cmd := range []domain.Command{"events", "no-topic"} {
		b.Run(string(cmd), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := db.policyFor(context.Background(), cmd, "acme"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkNoteApplied measures what every node pays to look at a log entry:
// here the claims that 128 callers committed together.
func BenchmarkNoteApplied(b *testing.B) {
	db, err := Open(Options{Path: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	NewTopicStore(db)
	batch := db.Raw().NewBatch()
	defer batch.Close()
	body := bytes.Repeat([]byte("x"), 600)
	for i := range 128 {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		if err := errors.Join(
			batch.Delete(KeyPending("events", "acme", 5, uint64(i), id), nil),
			batch.Set(KeyInprog("events", "acme", id), nil, nil),
			batch.Set(KeyTask(id), body, nil),
			batch.Set(KeyTTLIndex(1, id), nil, nil),
		); err != nil {
			b.Fatal(err)
		}
	}
	repr := batch.Repr()
	b.SetBytes(int64(len(repr)))
	b.ReportAllocs()
	for b.Loop() {
		db.NoteApplied(repr)
	}
}
