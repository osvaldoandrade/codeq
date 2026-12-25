package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// fanned is the topic "events" of the tenant "acme" and what is published to it.
type fanned struct {
	t         *testing.T
	db        *DB
	waiting   *WaitingTasks
	topics    *TopicStore
	tasks     *TaskRepository
	publisher *Publisher
}

// newFanned creates the topic, which allows the priorities 0 and 3, with
// subscriptions of these names.
func newFanned(t *testing.T, names ...string) *fanned {
	t.Helper()
	return newFannedWith(t, limits.Limits{}, names...)
}

func newFannedWith(t *testing.T, declared limits.Limits, names ...string) *fanned {
	t.Helper()
	db, waiting := openTestDB(t), NewWaitingTasks(declared)
	db.CountWaitingIn(waiting)
	f := &fanned{t: t, db: db, waiting: waiting, topics: NewTopicStore(db), tasks: NewTaskRepository(db, time.UTC, "fixed", 1, 5)}
	f.publisher = NewPublisher(f.topics, f.tasks)
	storeTopic(t, f.topics, mustTopic(t, "acme", 0, testNow))
	for _, name := range names {
		f.subscribe(name, nil)
	}
	return f
}

func (f *fanned) subscribe(name string, filter map[string]string) {
	f.t.Helper()
	sub := subscriptionOf(f.t, "acme", name, 5, testNow)
	if filter != nil {
		sub.Filter = &queuetopic.Filter{Metadata: filter}
	}
	storeSubscription(f.t, f.topics, sub)
}

// message is one that the publisher named.
func message(id string) fanout.Message {
	return fanout.Message{ID: id, Named: true, TenantID: "acme", Topic: "events", Payload: `{"n":1}`}
}

func (f *fanned) publish(m fanout.Message) fanout.Published {
	f.t.Helper()
	out, err := f.publisher.Publish(f.t.Context(), m)
	if err != nil {
		f.t.Fatalf("publish %s: %v", m.ID, err)
	}
	return out
}

// refused publishes a message that must be refused with err, and requires that
// nothing was written.
func (f *fanned) refused(m fanout.Message, want error, when string) {
	f.t.Helper()
	before := f.stored()
	out, err := f.publisher.Publish(f.t.Context(), m)
	if !errors.Is(err, want) || out.Stored != 0 || out.MessageID != m.ID {
		f.t.Errorf("%s: %+v, %v; want %v", when, out, err, want)
	}
	if after := f.stored(); !reflect.DeepEqual(after, before) {
		f.t.Errorf("%s: a refused publish changed the store from %v to %v", when, before, after)
	}
}

// stored returns every task there is.
func (f *fanned) stored() map[string]string {
	f.t.Helper()
	it, err := f.db.Iter([]byte(pTasks), prefixUpper([]byte(pTasks)))
	if err != nil {
		f.t.Fatal(err)
	}
	defer it.Close()
	tasks := map[string]string{}
	for valid := it.First(); valid; valid = it.Next() {
		tasks[strings.TrimPrefix(string(it.Key()), pTasks)] = string(it.Value())
	}
	return tasks
}

func (f *fanned) queue(name string) domain.QueueStats {
	f.t.Helper()
	stats, err := f.tasks.QueueStats(f.t.Context(), queuetopic.SubscriptionCommand("events", name), "acme")
	if err != nil {
		f.t.Fatal(err)
	}
	return *stats
}

// receivers names the subscriptions a publish answers with.
func receivers(out fanout.Published) string {
	var all []string
	for _, c := range out.Tasks {
		if c.ID != fanout.CopyID(out.MessageID, c.Subscription) {
			return fmt.Sprintf("the copy for %s has the ID %s", c.Subscription, c.ID)
		}
		all = append(all, c.Subscription)
	}
	return strings.Join(all, " ")
}

// Each subscription that accepts the message gets a task of its own, which its
// workers claim, with everything the publisher said.
func TestPublish(t *testing.T) {
	f := newFanned(t, "search", "audit")
	f.subscribe("billing", map[string]string{"region": "eu"})
	m := message("m-1")
	m.Priority, m.Webhook, m.MaxDeferrals, m.TraceParent, m.TraceState = 3, "https://example.com/done", 4, "00-a-b-01", "k=v"
	m.Metadata = map[string]string{"region": "eu", "owner": "shop"}
	out := f.publish(m)
	if receivers(out) != "audit billing search" || out.Stored != 3 || out.Repeated {
		t.Fatalf("published %+v", out)
	}
	for _, name := range []string{"audit", "billing", "search"} {
		sub, err := f.topics.GetSubscription(t.Context(), "acme", "events", name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.tasks.Get(t.Context(), "m-1:"+name)
		if err != nil {
			t.Fatal(err)
		}
		if want := m.Copy(sub, fanout.Recipients{{"audit", "billing", "search"}}, got.CreatedAt); !reflect.DeepEqual(got, want) {
			t.Errorf("stored %+v\nwant   %+v", got, want)
		}
		claimed, ok, err := f.tasks.Claim(t.Context(), "w", []domain.Command{sub.Command}, 60, 10, 5, "acme")
		if err != nil || !ok || claimed.ID != got.ID || claimed.MessageID != "m-1" || claimed.Subscription != name || claimed.Recipients != nil {
			t.Fatalf("claim of %s: %+v, %v", sub.Command, claimed, err)
		}
		if again, err := f.tasks.Get(t.Context(), got.ID); err != nil || len(again.Recipients) != 1 {
			t.Fatalf("the claim changed the recipients: %+v, %v", again, err)
		}
		if queue := f.queue(name); queue.Ready != 0 || queue.InProgress != 1 {
			t.Errorf("the queue of %s after its claim: %+v", name, queue)
		}
	}

	m = message("generated")
	m.Named = false
	if out := f.publish(m); receivers(out) != "audit search" || out.Stored != 2 {
		t.Fatalf("a message that the filter of billing does not let through: %+v", out)
	}
}

// All copies are one entry of the log, however many there are, and a repeat is
// none.
func TestPublishIsOneCommit(t *testing.T) {
	log := &replicatedLog{}
	v := newVoter(t, log)
	v.lead(1)
	storeTopic(t, v.topics, mustTopic(t, "acme", 0, testNow))
	for _, name := range []string{"audit", "billing", "search"} {
		storeSubscription(t, v.topics, subscriptionOf(t, "acme", name, 5, testNow))
	}
	before := log.len()
	for range 2 {
		if out, err := NewPublisher(v.topics, v.tasks).Publish(t.Context(), message("m-1")); err != nil || len(out.Tasks) != 3 {
			t.Fatalf("publish: %+v, %v", out, err)
		}
		if n := log.len() - before; n != 1 {
			t.Fatalf("a publish and its repeat took %d entries", n)
		}
	}
}

// The first publish of a message decides who gets it. A repeat has the same answer
// and stores nothing, whatever has happened to the topic and the copies since.
func TestRepeatedPublish(t *testing.T) {
	remove := func(ids ...string) func(*fanned) {
		return func(f *fanned) {
			for _, id := range ids {
				if err := f.db.Delete(KeyTask(id)); err != nil {
					f.t.Fatal(err)
				}
			}
		}
	}
	for name, since := range map[string]func(*fanned){
		"nothing happened": func(*fanned) {},
		"the copies were claimed": func(f *fanned) {
			if _, ok, err := f.tasks.Claim(f.t.Context(), "w", []domain.Command{"events:audit"}, 60, 10, 5, "acme"); err != nil || !ok {
				f.t.Fatalf("claim: %v, %v", ok, err)
			}
		},
		"there is another subscription":            func(f *fanned) { f.subscribe("late", nil) },
		"a filter does not let it through anymore": func(f *fanned) { f.subscribe("billing", map[string]string{"region": "us"}) },
		"a filter lets it through now":             func(f *fanned) { f.subscribe("us-only", nil) },
		"a copy was finished and removed":          remove("m-1:audit"),
		"one copy is left":                         remove("m-1:audit", "m-1:search"),
		"a subscription was deleted": func(f *fanned) {
			if err := f.topics.DeleteSubscription(f.t.Context(), "acme", "events", "billing", vacant); err != nil {
				f.t.Fatal(err)
			}
		},
		"the topic has other priorities": func(f *fanned) {
			topic := mustTopic(f.t, "acme", 0, testNow)
			topic.Policy.PriorityTiers = []int{5}
			storeTopic(f.t, f.topics, topic)
		},
		"the volume is full": func(f *fanned) { f.db.SetCreateAdmission(func() error { return domain.ErrStorageCapacity }) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFanned(t, "audit", "billing", "search")
			f.subscribe("us-only", map[string]string{"region": "us"})
			first := f.publish(message("m-1"))
			since(f)
			before := f.stored()
			for range 2 {
				if again := f.publish(message("m-1")); !slices.Equal(again.Tasks, first.Tasks) || again.Stored != 0 || !again.Repeated {
					t.Errorf("repeat: %+v, want the tasks of %+v", again, first)
				}
			}
			if after := f.stored(); !reflect.DeepEqual(after, before) {
				t.Errorf("the repeat changed the tasks from %v to %v", before, after)
			}
		})
	}

	// Without a copy the server knows nothing of the message any more.
	f := newFanned(t, "audit", "billing")
	f.publish(message("m-1"))
	remove("m-1:audit", "m-1:billing")(f)
	f.subscribe("late", nil)
	if again := f.publish(message("m-1")); receivers(again) != "audit billing late" || again.Stored != 3 || again.Repeated {
		t.Errorf("after every copy is gone: %+v", again)
	}
}

// A message that cannot be stored for all of its recipients is stored for none.
func TestRefusedPublish(t *testing.T) {
	f := newFanned(t, "audit", "billing")
	f.publish(message("m-1"))

	other := message("m-1")
	other.Payload = `{"n":2}`
	f.refused(other, domain.ErrTaskIDConflict, "another payload")
	other = message("m-1")
	other.Metadata = map[string]string{"region": "eu"}
	f.refused(other, domain.ErrTaskIDConflict, "other metadata")

	// Task IDs are shared by all topics and all tenants, and so are the ones of
	// the copies.
	storeTopic(t, f.topics, namedTopic(t, "acme", "returns", testPolicy(0)))
	storeTopic(t, f.topics, mustTopic(t, "umbrella", 0, testNow))
	for tenant, topic := range map[string]string{"acme": "returns", "umbrella": "events"} {
		for _, name := range []string{"aaa", "billing"} {
			sub, err := queuetopic.NewSubscription(tenant, topic, name, testPolicy(0), nil, testNow)
			if err != nil {
				t.Fatal(err)
			}
			storeSubscription(t, f.topics, sub)
		}
		other = message("m-1")
		other.TenantID, other.Topic = tenant, topic
		f.refused(other, domain.ErrTaskIDConflict, "the ID of a message to "+tenant+"."+topic)
	}

	if _, err := f.tasks.EnqueueNamed(t.Context(), "m-2:billing", "events:billing", `{"n":1}`, 0, "", 5, time.Time{}, "acme"); err != nil {
		t.Fatal(err)
	}
	f.refused(message("m-2"), domain.ErrTaskIDConflict, "a task that somebody created has the ID of a copy")

	for id, until := range map[string]time.Time{"m-3": time.Now().Add(time.Hour), "m-4": time.Now().Add(-time.Hour)} {
		body, err := json.Marshal(absoluteIdentity{ID: id + ":billing", TenantID: "acme", TopicID: "acme.jobs", Hash: strings.Repeat("0", 64), CreatedAt: testNow, ExpiresAt: testNow, ReplayUntil: until})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.Set(absoluteKey(id+":billing"), body); err != nil {
			t.Fatal(err)
		}
	}
	f.refused(message("m-3"), domain.ErrTaskIDConflict, "the ID of a copy belonged to a task with a deadline")
	if out := f.publish(message("m-4")); out.Stored != 2 {
		t.Errorf("the ID of such a task is free again: %+v", out)
	}

	for _, name := range []string{"nothing", "events:billing", "events:nobody", ""} {
		unknown := message("m-5")
		unknown.Topic = name
		f.refused(unknown, domain.ErrNotFound, fmt.Sprintf("there is no topic %q", name))
	}
	if err := f.db.Set(KeyTask("m-6:billing"), []byte(`{`)); err != nil {
		t.Fatal(err)
	}
	if out, err := f.publisher.Publish(t.Context(), message("m-6")); err == nil || domain.CodeOf(err) != "internal" || out.Stored != 0 {
		t.Errorf("a stored task that cannot be read: %+v, %v", out, err)
	}
	f.db.SetCreateAdmission(func() error { return domain.ErrStorageCapacity })
	f.refused(message("m-7"), domain.ErrStorageCapacity, "a full volume")

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.publisher.Publish(ended, message("m-8")); !errors.Is(err, context.Canceled) {
		t.Errorf("nobody waits for the answer: %v", err)
	}
	if _, err := NewPublisher(f.topics, f.tasks, f.tasks).Publish(t.Context(), message("m-9")); !errors.Is(err, domain.ErrFeatureUnavailable) {
		t.Errorf("two shards: %v", err)
	}
}

// A publish needs a place in the queue of every subscription that has yet to get
// the message. When one of them is full nobody gets it, and the publisher tries
// again. A message that is stored already needs no place.
func TestPublishNeedsAPlaceInEveryQueue(t *testing.T) {
	const quota = 3
	f := newFannedWith(t, limits.Limits{MaxQueuedPerQueue: quota}, "audit", "billing", "search")
	for n := range quota - 1 {
		f.publish(message(fmt.Sprintf("m-%d", n)))
	}
	if _, err := f.tasks.Enqueue(t.Context(), "events:billing", `{}`, 0, "", 5, "", "", "", time.Time{}, "acme"); err != nil {
		t.Fatal(err)
	}
	refusals := quotaRefusals(t)
	f.refused(message("one-more"), domain.ErrQueueFull, "the queue of billing is full")
	if _, err := f.publisher.Publish(t.Context(), message("one-more")); !strings.Contains(fmt.Sprint(err), "events:billing: 3 tasks wait") {
		t.Errorf("the refusal does not say which queue is full: %v", err)
	}
	if got := quotaRefusals(t) - refusals; got != 2 {
		t.Errorf("two publishes were refused, and %v refusals counted", got)
	}
	if again := f.publish(message("m-0")); again.Stored != 0 || len(again.Tasks) != 3 {
		t.Errorf("the repeat of a stored message: %+v", again)
	}
	for _, name := range []string{"audit", "search"} {
		if queue := f.queue(name); queue.Ready != quota-1 {
			t.Errorf("%d tasks wait for %s, want %d", queue.Ready, name, quota-1)
		}
	}
	requireCounted(t, "after the refusals", f.waiting, f.db)

	if _, ok, err := f.tasks.Claim(t.Context(), "w", []domain.Command{"events:billing"}, 60, 10, 5, "acme"); err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	f.publish(message("one-more"))
	f.refused(message("two-more"), domain.ErrQueueFull, "every queue is full")
	requireCounted(t, "at the end", f.waiting, f.db)
}

// Publishers that meet at the last place do not get past the quota, and none of
// them leaves half a message.
func TestQuotaIsExactForConcurrentPublishes(t *testing.T) {
	const quota, publishers = 5, 20
	f := newFannedWith(t, limits.Limits{MaxQueuedPerQueue: quota}, "audit", "billing")
	var published atomic.Int64
	var wg sync.WaitGroup
	for p := range publishers {
		wg.Go(func() {
			switch out, err := f.publisher.Publish(context.Background(), message(fmt.Sprintf("m-%d", p))); {
			case err == nil && out.Stored == 2:
				published.Add(1)
			case !errors.Is(err, domain.ErrQueueFull) || out.Stored != 0:
				t.Errorf("publish: %+v, %v", out, err)
			}
		})
	}
	wg.Wait()
	if got := published.Load(); got != quota {
		t.Errorf("%d messages were published, want %d", got, quota)
	}
	for _, name := range []string{"audit", "billing"} {
		if queue := f.queue(name); queue.Ready != quota {
			t.Errorf("%d tasks wait for %s, want %d", queue.Ready, name, quota)
		}
	}
	requireCounted(t, "at the end", f.waiting, f.db)
}

// The topic decides which priorities a publisher may ask for, also when nobody
// gets the message. The tiers of a subscription refuse nothing: by then others
// could have their copy.
func TestPublishFollowsTheTiersOfTheTopic(t *testing.T) {
	f := newFanned(t)
	m := message("m-1")
	m.Priority = 4
	f.refused(m, domain.ErrInvalidRequest, "a priority the topic does not allow, without a recipient")
	m.Priority = 3
	if out := f.publish(m); len(out.Tasks) != 0 || out.Tasks == nil || out.Stored != 0 || out.Repeated {
		t.Errorf("a topic without subscriptions: %+v", out)
	}
	sub := subscriptionOf(t, "acme", "billing", 5, testNow)
	sub.Policy.PriorityTiers = []int{0}
	storeSubscription(t, f.topics, sub)
	f.publish(m)
	if stored, err := f.tasks.Get(t.Context(), "m-1:billing"); err != nil || stored.Priority != 3 {
		t.Errorf("the copy for a subscription without that tier: %+v, %v", stored, err)
	}
	m.ID, m.Priority = "m-2", 4
	f.refused(m, domain.ErrInvalidRequest, "a priority the topic does not allow")
}

func TestPublishForLater(t *testing.T) {
	f := newFanned(t, "audit", "billing")
	m := message("m-1")
	m.VisibleAt = time.Now().Add(time.Hour)
	if out := f.publish(m); out.Stored != 2 {
		t.Fatalf("published %+v", out)
	}
	for _, name := range []string{"audit", "billing"} {
		if queue := f.queue(name); queue.Delayed != 1 || queue.Ready != 0 {
			t.Errorf("the queue of %s: %+v", name, queue)
		}
	}
}

// However many publishers bring one message at the same time, each subscription
// gets it once.
func TestPublishMeetsItself(t *testing.T) {
	f := newFanned(t, "audit", "billing", "search")
	const messages, publishers = 20, 8
	stored := make([]int, publishers)
	var wg sync.WaitGroup
	for p := range publishers {
		wg.Go(func() {
			for n := range messages {
				out, err := f.publisher.Publish(context.Background(), message(fmt.Sprintf("m-%d", n)))
				if err != nil || len(out.Tasks) != 3 {
					t.Errorf("publisher %d: %+v, %v", p, out, err)
				}
				stored[p] += out.Stored
			}
		})
	}
	wg.Wait()
	total := 0
	for _, n := range stored {
		total += n
	}
	if total != 3*messages {
		t.Errorf("%d copies were stored, want %d", total, 3*messages)
	}
	requireCounted(t, "at the end", f.waiting, f.db)
	for _, name := range []string{"audit", "billing", "search"} {
		if queue := f.queue(name); queue.Ready != messages {
			t.Errorf("%d copies wait for %s, want %d", queue.Ready, name, messages)
		}
	}
}

// A create and a publish can want the same task ID. Whoever comes first has it,
// and the other one leaves no trace.
func TestPublishMeetsANamedCreate(t *testing.T) {
	f := newFanned(t, "audit", "billing")
	for n := range 50 {
		id := fmt.Sprintf("m-%d", n)
		var out fanout.Published
		var publishErr, createErr error
		var created *domain.Task
		var wg sync.WaitGroup
		wg.Go(func() { out, publishErr = f.publisher.Publish(context.Background(), message(id)) })
		wg.Go(func() {
			created, createErr = f.tasks.EnqueueNamed(context.Background(), id+":billing", "jobs", `{}`, 0, "", 5, time.Time{}, "acme")
		})
		wg.Wait()
		if createErr != nil {
			t.Fatal(createErr)
		}
		_, auditErr := f.tasks.Get(t.Context(), id+":audit")
		switch {
		case publishErr == nil && out.Stored == 2 && created.MessageID == id && auditErr == nil:
		case errors.Is(publishErr, domain.ErrTaskIDConflict) && created.Command == "jobs" && errors.Is(auditErr, domain.ErrTaskNotFound):
		default:
			t.Fatalf("publish %+v, %v; create %+v; the copy for audit: %v", out, publishErr, created, auditErr)
		}
	}
}

// Once a subscription is deleted nothing arrives in its queue any more, not even
// from a publish that was on its way.
func TestPublishMeetsTheDeletionOfASubscription(t *testing.T) {
	f := newFanned(t, "audit")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for p := range 4 {
		wg.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := f.publisher.Publish(context.Background(), message(fmt.Sprintf("m-%d-%d", p, n))); err != nil {
					t.Errorf("publish: %v", err)
					return
				}
			}
		})
	}
	defer wg.Wait()
	defer close(stop)
	empty := func(ctx context.Context) error {
		for {
			out, err := f.tasks.PurgeQueue(ctx, "events:billing", "acme", domain.QueueStateReady, 100)
			if err != nil || !out.Remaining {
				return err
			}
		}
	}
	for range 25 {
		f.subscribe("billing", nil)
		for f.queue("billing").Ready == 0 { // the publishers go on until one arrives
			if t.Failed() {
				return
			}
		}
		if err := f.topics.DeleteSubscription(t.Context(), "acme", "events", "billing", empty); err != nil {
			t.Fatal(err)
		}
		if queue := f.queue("billing"); queue.Ready != 0 {
			t.Fatalf("%d tasks wait for a subscription that is gone", queue.Ready)
		}
	}
}
