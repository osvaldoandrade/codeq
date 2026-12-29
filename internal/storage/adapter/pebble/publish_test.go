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
	shards    []*DB // the first one has the catalog
	waiting   *WaitingTasks
	topics    *TopicStore
	tasks     *ShardedTaskRepository
	publisher *Publisher
}

// fannedOn are the stores a publish is tested on, by the number of their shards.
var fannedOn = map[string]int{"one shard": 1, "three shards": 3}

// newFanned creates the topic, which allows the priorities 0 and 3, with
// subscriptions of these names.
func newFanned(t *testing.T, shards int, names ...string) *fanned {
	t.Helper()
	return newFannedWith(t, shards, 0, names...)
}

// newFannedWith is newFanned with a quota for every queue.
func newFannedWith(t *testing.T, shards int, quota int64, names ...string) *fanned {
	t.Helper()
	dbs := make([]*DB, shards)
	for i := range dbs {
		dbs[i] = openTestDB(t)
	}
	return newFannedOver(t, dbs, quota, names...)
}

// newFannedOver is newFannedWith for stores that nobody has used yet.
func newFannedOver(t *testing.T, dbs []*DB, quota int64, names ...string) *fanned {
	t.Helper()
	f := &fanned{t: t, shards: dbs, waiting: NewWaitingTasks(limits.Limits{MaxQueuedPerQueue: quota})}
	repos := make([]*TaskRepository, len(dbs))
	for i, db := range dbs {
		db.CountWaitingIn(f.waiting)
		repos[i] = NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	}
	f.topics, f.tasks = NewTopicStore(dbs[0]), mustShardedTasks(repos)
	f.publisher = NewPublisher(f.topics, repos...)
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

// unsubscribe deletes a subscription and leaves the tasks in its queue.
func (f *fanned) unsubscribe(name string) {
	f.t.Helper()
	if err := f.topics.DeleteSubscription(f.t.Context(), "acme", "events", name, vacant); err != nil {
		f.t.Fatal(err)
	}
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
	tasks := map[string]string{}
	for i, db := range f.shards {
		it, err := db.Iter([]byte(pTasks), prefixUpper([]byte(pTasks)))
		if err != nil {
			f.t.Fatal(err)
		}
		for valid := it.First(); valid; valid = it.Next() {
			id := strings.TrimPrefix(string(it.Key()), pTasks)
			if f.tasks.shardOf(id) != i {
				f.t.Errorf("the task %s is in shard %d, where nobody looks for it", id, i)
			}
			tasks[id] = string(it.Value())
		}
		if err := it.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	return tasks
}

// shard returns the store that has the task with this ID.
func (f *fanned) shard(id string) *DB { return f.shards[f.tasks.shardOf(id)] }

// remove deletes tasks as the retention does.
func (f *fanned) remove(ids ...string) {
	f.t.Helper()
	for _, id := range ids {
		if err := f.shard(id).Delete(KeyTask(id)); err != nil {
			f.t.Fatal(err)
		}
	}
}

// create stores a task that is no copy of a message.
func (f *fanned) create(id string, cmd domain.Command) (*domain.Task, error) {
	return f.tasks.Enqueue(context.Background(), cmd, `{"n":1}`, 0, "", 5, "", "", id, time.Time{}, "acme")
}

// refuseCreates makes every shard refuse new tasks.
func (f *fanned) refuseCreates() {
	for _, db := range f.shards {
		db.SetCreateAdmission(func() error { return domain.ErrStorageCapacity })
	}
}

// sharing returns which copies of a small message share a batch.
func sharing(tasks *ShardedTaskRepository, id string, names ...string) fanout.Recipients {
	held := make(fanout.Recipients, len(tasks.shards))
	for _, name := range names {
		i := tasks.shardOf(fanout.CopyID(id, name))
		held[i] = append(held[i], name)
	}
	return slices.DeleteFunc(held, func(group []string) bool { return len(group) == 0 })
}

// idFor returns the ID of a message whose copies are stored in these groups. The
// number of shards may not be a power of two: the hash of the ID puts the copies
// for some names on different shards then, whatever the message is called.
func (f *fanned) idFor(groups ...[]string) string {
	f.t.Helper()
	for n := range 1000 {
		if id := fmt.Sprintf("m-%d", n); reflect.DeepEqual(sharing(f.tasks, id, slices.Concat(groups...)...), fanout.Recipients(groups)) {
			return id
		}
	}
	f.t.Fatalf("no message is stored in the groups %v", groups)
	return ""
}

// requireCounted fails unless the counts of the waiting tasks are right.
func (f *fanned) requireCounted(when string) {
	f.t.Helper()
	requireCounted(f.t, when, f.waiting, f.shards...)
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
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "search", "audit")
			f.subscribe("billing", map[string]string{"region": "eu"})
			m := message("m-1")
			m.Priority, m.Webhook, m.MaxDeferrals, m.TraceParent, m.TraceState = 3, "https://example.com/done", 4, "00-a-b-01", "k=v"
			m.Metadata = map[string]string{"region": "eu", "owner": "shop"}
			out := f.publish(m)
			if receivers(out) != "audit billing search" || out.Stored != 3 || out.Repeated {
				t.Fatalf("published %+v", out)
			}
			for _, name := range []string{"audit", "billing", "search"} {
				f.requireCopy(m, name, sharing(f.tasks, "m-1", "audit", "billing", "search"))
			}

			m = message("generated")
			m.Named = false
			if out = f.publish(m); receivers(out) != "audit search" || out.Stored != 2 {
				t.Fatalf("a message that the filter of billing does not let through: %+v", out)
			}
		})
	}
}

// requireCopy fails unless the copy of m for a subscription is what it should be,
// and the first task that a worker of the subscription claims.
func (f *fanned) requireCopy(m fanout.Message, name string, recipients fanout.Recipients) {
	f.t.Helper()
	sub, err := f.topics.GetSubscription(f.t.Context(), "acme", "events", name)
	if err != nil {
		f.t.Fatal(err)
	}
	got, err := f.tasks.Get(f.t.Context(), fanout.CopyID(m.ID, name))
	if err != nil {
		f.t.Fatal(err)
	}
	if want := m.Copy(sub, recipients, got.CreatedAt); !reflect.DeepEqual(got, want) {
		f.t.Errorf("stored %+v\nwant   %+v", got, want)
	}
	claimed, ok, err := f.tasks.Claim(f.t.Context(), "w", []domain.Command{sub.Command}, 60, 10, 5, "acme")
	if err != nil || !ok || claimed.ID != got.ID || claimed.MessageID != m.ID || claimed.Subscription != name || claimed.Recipients != nil {
		f.t.Fatalf("claim of %s: %+v, %v", sub.Command, claimed, err)
	}
	if again, err := f.tasks.Get(f.t.Context(), got.ID); err != nil || !reflect.DeepEqual(again.Recipients, got.Recipients) {
		f.t.Fatalf("the claim changed the recipients: %+v, %v", again, err)
	}
	if queue := f.queue(name); queue.Ready != 0 || queue.InProgress != 1 {
		f.t.Errorf("the queue of %s after its claim: %+v", name, queue)
	}
}

// All copies of a shard are one entry of its log, however many there are, and a
// repeat is none.
func TestPublishIsOneCommitPerShard(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			s := newShardedFailover(t, shards)
			topics, names := s.groups[0].before.topics, []string{"audit", "billing", "crm", "mail", "search"}
			storeTopic(t, topics, mustTopic(t, "acme", 0, testNow))
			for _, name := range names {
				storeSubscription(t, topics, subscriptionOf(t, "acme", name, 5, testNow))
			}
			before := s.written()
			for range 2 {
				if out, err := NewPublisher(topics, s.before.shards...).Publish(t.Context(), message("m-1")); err != nil || len(out.Tasks) != len(names) {
					t.Fatalf("publish: %+v, %v", out, err)
				}
				if n, want := s.written()-before, len(sharing(s.before, "m-1", names...)); n != want {
					t.Fatalf("a publish and its repeat took %d entries, want %d", n, want)
				}
			}
		})
	}
}

// The copies of a shard are split when their payloads together are more than one
// entry of the log should have.
func TestPublishSplitsLargeMessages(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e"}
	for size, want := range map[int]fanout.Recipients{
		0:                   {names},
		maxGroupBytes / 5:   {names},
		maxGroupBytes/5 + 1: {{"a", "b", "c", "d"}, {"e"}},
		maxGroupBytes / 2:   {{"a", "b"}, {"c", "d"}, {"e"}},
		maxGroupBytes + 1:   {{"a"}, {"b"}, {"c"}, {"d"}, {"e"}},
	} {
		w := &publish{Publisher: NewPublisher(nil, nil), m: fanout.Message{ID: "m-1", Payload: strings.Repeat("x", size)}}
		if got := w.group(names); !reflect.DeepEqual(got, want) {
			t.Errorf("a payload of %d bytes: %v, want %v", size, got, want)
		}
	}
}

// The first publish of a message decides who gets it. A repeat has the same answer
// and stores nothing, whatever has happened to the topic and the copies since.
func TestRepeatedPublish(t *testing.T) {
	for name, since := range map[string]func(f *fanned, id string){
		"nothing happened": func(*fanned, string) {},
		"the copies were claimed": func(f *fanned, _ string) {
			if _, ok, err := f.tasks.Claim(f.t.Context(), "w", []domain.Command{"events:audit"}, 60, 10, 5, "acme"); err != nil || !ok {
				f.t.Fatalf("claim: %v, %v", ok, err)
			}
		},
		"there is another subscription":            func(f *fanned, _ string) { f.subscribe("late", nil) },
		"a filter does not let it through anymore": func(f *fanned, _ string) { f.subscribe("billing", map[string]string{"region": "us"}) },
		"a filter lets it through now":             func(f *fanned, _ string) { f.subscribe("us-only", nil) },
		"a copy was finished and removed":          func(f *fanned, id string) { f.remove(id + ":audit") },
		"one copy is left":                         func(f *fanned, id string) { f.remove(id+":audit", id+":search") },
		"a subscription was deleted":               func(f *fanned, _ string) { f.unsubscribe("billing") },
		"the topic has other priorities": func(f *fanned, _ string) {
			topic := mustTopic(f.t, "acme", 0, testNow)
			topic.Policy.PriorityTiers = []int{5}
			storeTopic(f.t, f.topics, topic)
		},
		"the volume is full": func(f *fanned, _ string) { f.refuseCreates() },
	} {
		t.Run(name, func(t *testing.T) {
			for store, shards := range fannedOn {
				t.Run(store, func(t *testing.T) {
					f, id := newFanned(t, shards, "audit", "billing", "search"), "m-1"
					if shards > 1 {
						id = f.idFor([]string{"audit"}, []string{"billing", "search"})
					}
					f.subscribe("us-only", map[string]string{"region": "us"})
					first := f.publish(message(id))
					since(f, id)
					before := f.stored()
					for range 2 {
						if again := f.publish(message(id)); !slices.Equal(again.Tasks, first.Tasks) || again.Stored != 0 || !again.Repeated {
							t.Errorf("repeat: %+v, want the tasks of %+v", again, first)
						}
					}
					if after := f.stored(); !reflect.DeepEqual(after, before) {
						t.Errorf("the repeat changed the tasks from %v to %v", before, after)
					}
				})
			}
		})
	}
}

// Without a copy the server knows nothing of a message any more, and a publish with
// its ID is a new one.
func TestPublishAfterEveryCopyIsGone(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit", "billing", "crm")
			first := f.publish(message("m-1"))
			f.unsubscribe("crm")
			f.subscribe("late", nil)
			f.remove("m-1:audit", "m-1:billing", "m-1:crm")
			if again := f.publish(message("m-1")); receivers(again) != "audit billing late" || again.Stored != 3 || again.Repeated {
				t.Errorf("published %+v", again)
			}
			// The subscription is back. The message that it got is gone, and the one
			// of now was not for it.
			f.subscribe("crm", nil)
			if again := f.publish(message("m-1")); receivers(again) != "audit billing late" || again.Stored != 0 || !again.Repeated {
				t.Errorf("the repeat of the second message: %+v, the first one was %+v", again, first)
			}
		})
	}
}

// A message is known by its copies, whatever subscriptions the topic has by then. A
// repeat finds them when the subscriptions they are for are deleted, one after the
// other and then all of them, and gives nothing to a subscription that has come
// since (#1005). With several shards every copy is on a shard of its own here, and
// the one that was stored last is deleted first: nothing that is left on the other
// shards says that this one was stored.
func TestRepeatFindsTheCopiesOfDeletedSubscriptions(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f, id := newFanned(t, shards, "audit", "billing", "search"), "m-1"
			if shards > 1 {
				id = f.idFor([]string{"audit"}, []string{"billing"}, []string{"search"})
			}
			first := f.publish(message(id))
			before := f.stored()
			for _, since := range []struct {
				what string
				do   func()
			}{
				{"the subscription whose copy was stored last is deleted", func() { f.unsubscribe("search") }},
				{"two of them are deleted", func() { f.unsubscribe("audit") }},
				{"all of them are deleted", func() { f.unsubscribe("billing") }},
				{"another subscription has come", func() { f.subscribe("late", nil) }},
				{"one of them is there again", func() { f.subscribe("audit", nil) }},
			} {
				since.do()
				if again := f.publish(message(id)); !slices.Equal(again.Tasks, first.Tasks) || again.Stored != 0 || !again.Repeated {
					t.Errorf("%s: the repeat is answered %+v, want the tasks of %+v", since.what, again, first)
				}
			}
			if after := f.stored(); !reflect.DeepEqual(after, before) {
				t.Errorf("the repeats changed the tasks from %v to %v", before, after)
			}

			other := message(id)
			other.Payload = `{"n":2}`
			f.refused(other, domain.ErrTaskIDConflict, "another payload under the ID of a message whose subscriptions are gone")

			// The ID is free when the last task of the message is gone.
			f.remove(id+":audit", id+":billing", id+":search")
			if out := f.publish(message(id)); receivers(out) != "audit late" || out.Stored != 2 || out.Repeated {
				t.Errorf("the tasks of the message are gone: %+v", out)
			}
		})
	}
}

// A leader of v0.9.0 took a repeat for a new message when the subscriptions of the
// first publish were gone, and stored it for the subscriptions of then. Nothing is
// stored differently since, so both are there after an upgrade: a repeat names the
// copies of both, stores nothing, and gives the message to nobody who came later.
func TestRepeatAfterAnOlderLeaderForgotTheMessage(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f, m := newFanned(t, shards, "audit"), message("m-1")
			f.publish(m)
			f.unsubscribe("audit")
			f.subscribe("late", nil)
			again := m.Copy(f.subscribed("late"), fanout.Recipients{{"late"}}, time.Now())
			body, err := json.Marshal(again)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.shard(again.ID).Set(KeyTask(again.ID), body); err != nil {
				t.Fatal(err)
			}
			f.subscribe("later", nil)
			before := f.stored()
			if out := f.publish(m); receivers(out) != "audit late" || out.Stored != 0 || !out.Repeated {
				t.Errorf("the repeat after the upgrade: %+v", out)
			}
			if after := f.stored(); !reflect.DeepEqual(after, before) {
				t.Errorf("the repeat changed the tasks from %v to %v", before, after)
			}
		})
	}
}

// A task is a copy of a message by what it says of itself, and not by its ID. A task
// that somebody created with such an ID, a message that is named after this one, and a
// message with the same ID in another topic change nothing for a repeat, as long as
// none of them has an ID that a copy of this one still needs.
func TestOtherTasksThatBeginLikeAMessage(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit", "gone")
			first := f.publish(message("m-1"))
			f.unsubscribe("gone")
			if _, err := f.create("m-1:ghost", "jobs"); err != nil {
				t.Fatal(err)
			}
			if out := f.publish(message("m-1:audit")); receivers(out) != "audit" {
				t.Fatalf("a message that is named like a copy of another one: %+v", out)
			}
			storeTopic(t, f.topics, namedTopic(t, "acme", "returns", testPolicy(0)))
			sub, err := queuetopic.NewSubscription("acme", "returns", "gone", testPolicy(0), nil, testNow)
			if err != nil {
				t.Fatal(err)
			}
			storeSubscription(t, f.topics, sub)
			elsewhere := message("m-2")
			elsewhere.Topic = "returns"
			f.publish(elsewhere)
			f.subscribe("late", nil)

			if again := f.publish(message("m-1")); !slices.Equal(again.Tasks, first.Tasks) || again.Stored != 0 {
				t.Errorf("the repeat is answered %+v, want the tasks of %+v", again, first)
			}
			// The topic has no subscription of that name, so the copy of the other
			// topic's message keeps nothing from being stored and is none of this one.
			if out := f.publish(message("m-2")); receivers(out) != "audit late" || out.Stored != 2 {
				t.Errorf("a message with the ID of one in another topic: %+v", out)
			}
		})
	}
}

// lookedAt returns how many task IDs a publish of m looks at, on all shards together,
// when it looks for copies whose subscriptions are gone.
func (f *fanned) lookedAt(m fanout.Message) int {
	f.t.Helper()
	w := &publish{Publisher: f.publisher, m: m, copies: map[string]*domain.Task{}}
	total := 0
	for _, shard := range f.publisher.shards {
		looked, err := w.search(shard)
		if err != nil {
			f.t.Fatal(err)
		}
		total += looked
	}
	return total
}

// put stores something under the ID of a task, as another tenant would have it.
func (f *fanned) put(ids ...string) {
	f.t.Helper()
	for _, id := range ids {
		if err := f.shard(id).Set(KeyTask(id), fmt.Appendf(nil, `{"id":%q,"tenantId":"umbrella"}`, id)); err != nil {
			f.t.Fatal(err)
		}
	}
}

// The tasks are stored by their IDs, so the copies of a message are next to each
// other. A publish reads them and nothing else: no task with another ID, and of the
// tasks that are named after the message one for each name. When there are more of
// those than a message can have copies, it does not read on.
func TestPublishReadsOnlyWhatBeginsLikeItsCopies(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit", "billing", "gone")
			for n := range 2000 {
				f.put(fmt.Sprintf("job-%04d", n), fmt.Sprintf("m-%04d:audit", n))
			}
			if looked := f.lookedAt(message("m-new")); looked != 0 {
				t.Errorf("a message that was never published: %d IDs were looked at, want none", looked)
			}
			f.publish(message("m-1"))
			f.unsubscribe("gone")
			if looked := f.lookedAt(message("m-1")); looked != 3 {
				t.Errorf("a message with three copies: %d IDs were looked at", looked)
			}

			// Three hundred tasks that are named after the message, under three names.
			parts := map[string]bool{}
			for n := range 100 {
				for _, part := range []string{"a", "b", "c"} {
					id := fmt.Sprintf("m-1:%s:%03d", part, n)
					f.put(id)
					parts[fmt.Sprintf("%s on shard %d", part, f.tasks.shardOf(id))] = true
				}
			}
			if looked := f.lookedAt(message("m-1")); looked != 3+len(parts) {
				t.Errorf("with 300 tasks named after it under three names: %d IDs were looked at, want the three copies and %d names", looked, len(parts))
			}
			if again := f.publish(message("m-1")); receivers(again) != "audit billing gone" || again.Stored != 0 {
				t.Errorf("the repeat: %+v", again)
			}

			// One more name than a publish looks at, on every shard.
			for n := range shards * (maxAlike + 1) * 2 {
				f.put(fmt.Sprintf("m-9:x%05d", n))
			}
			f.refused(message("m-9"), domain.ErrTaskIDConflict, "too many task IDs begin with the ID of the message")
			if looked := f.lookedAt(message("m-1")); looked != 3+len(parts) {
				t.Errorf("the tasks named after another message cost this one %d looks", looked)
			}
		})
	}
}

// A message that cannot be stored for all of its recipients is stored for none.
func TestRefusedPublish(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit", "billing")
			f.publish(message("m-1"))

			other := message("m-1")
			other.Payload = `{"n":2}`
			f.refused(other, domain.ErrTaskIDConflict, "another payload")
			other = message("m-1")
			other.Metadata = map[string]string{"region": "eu"}
			f.refused(other, domain.ErrTaskIDConflict, "other metadata")

			for _, name := range []string{"nothing", "events:billing", "events:nobody", ""} {
				unknown := message("m-5")
				unknown.Topic = name
				f.refused(unknown, domain.ErrNotFound, fmt.Sprintf("there is no topic %q", name))
			}
			if err := f.shard("m-6:billing").Set(KeyTask("m-6:billing"), []byte(`{`)); err != nil {
				t.Fatal(err)
			}
			if out, err := f.publisher.Publish(t.Context(), message("m-6")); err == nil || domain.CodeOf(err) != "internal" || out.Stored != 0 {
				t.Errorf("a stored task that cannot be read: %+v, %v", out, err)
			}
			f.refuseCreates()
			f.refused(message("m-7"), domain.ErrStorageCapacity, "a full volume")

			ended, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := f.publisher.Publish(ended, message("m-8")); !errors.Is(err, context.Canceled) {
				t.Errorf("nobody waits for the answer: %v", err)
			}
		})
	}
}

// Task IDs are shared by all topics and all tenants, and so are the ones of the
// copies. A copy whose ID is taken keeps the message from everybody.
func TestPublishNeedsTheIDOfEveryCopy(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit", "billing")
			f.publish(message("m-1"))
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
				other := message("m-1")
				other.TenantID, other.Topic = tenant, topic
				f.refused(other, domain.ErrTaskIDConflict, "the ID of a message to "+tenant+"."+topic)
			}

			if _, err := f.create("m-2:billing", "events:billing"); err != nil {
				t.Fatal(err)
			}
			f.refused(message("m-2"), domain.ErrTaskIDConflict, "a task that somebody created has the ID of a copy")

			for id, until := range map[string]time.Time{"m-3:billing": time.Now().Add(time.Hour), "m-4:billing": time.Now().Add(-time.Hour)} {
				body, err := json.Marshal(absoluteIdentity{ID: id, TenantID: "acme", TopicID: "acme.jobs", Hash: strings.Repeat("0", 64), CreatedAt: testNow, ExpiresAt: testNow, ReplayUntil: until})
				if err != nil {
					t.Fatal(err)
				}
				if err := f.shard(id).Set(absoluteKey(id), body); err != nil {
					t.Fatal(err)
				}
			}
			f.refused(message("m-3"), domain.ErrTaskIDConflict, "the ID of a copy belonged to a task with a deadline")
			if out := f.publish(message("m-4")); out.Stored != 2 {
				t.Errorf("the ID of such a task is free again: %+v", out)
			}
		})
	}
}

// A publish needs a place in the queue of every subscription that has yet to get
// the message. When one of them is full nobody gets it, and the publisher tries
// again. A message that is stored already needs no place.
func TestPublishNeedsAPlaceInEveryQueue(t *testing.T) {
	const quota = 3
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFannedWith(t, shards, quota, "audit", "billing", "search")
			for n := range quota - 1 {
				f.publish(message(fmt.Sprintf("m-%d", n)))
			}
			if _, err := f.create("another", "events:billing"); err != nil {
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
			f.requireCounted("after the refusals")

			if _, ok, err := f.tasks.Claim(t.Context(), "w", []domain.Command{"events:billing"}, 60, 10, 5, "acme"); err != nil || !ok {
				t.Fatalf("claim: %v, %v", ok, err)
			}
			f.publish(message("one-more"))
			f.refused(message("two-more"), domain.ErrQueueFull, "every queue is full")
			f.requireCounted("at the end")
		})
	}
}

// Publishers that meet at the last place do not get past the quota, and none of
// them leaves half a message.
func TestQuotaIsExactForConcurrentPublishes(t *testing.T) {
	const quota, publishers = 5, 20
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFannedWith(t, shards, quota, "audit", "billing")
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
			f.requireCounted("at the end")
		})
	}
}

// The topic decides which priorities a publisher may ask for, also when nobody
// gets the message. The tiers of a subscription refuse nothing: by then others
// could have their copy.
func TestPublishFollowsTheTiersOfTheTopic(t *testing.T) {
	f := newFanned(t, 1)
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
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit", "billing")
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
		})
	}
}

// However many publishers bring one message at the same time, each subscription
// gets it once.
func TestPublishMeetsItself(t *testing.T) {
	const messages, publishers = 20, 8
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit", "billing", "search")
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
			f.requireCounted("at the end")
			for _, name := range []string{"audit", "billing", "search"} {
				if queue := f.queue(name); queue.Ready != messages {
					t.Errorf("%d copies wait for %s, want %d", queue.Ready, name, messages)
				}
			}
		})
	}
}

// A create and a publish can want the same task ID. Whoever comes first has it,
// and the other one leaves no trace.
func TestPublishMeetsANamedCreate(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit", "billing")
			for n := range 50 {
				id := fmt.Sprintf("m-%d", n)
				var out fanout.Published
				var publishErr, createErr error
				var created *domain.Task
				var wg sync.WaitGroup
				wg.Go(func() { out, publishErr = f.publisher.Publish(context.Background(), message(id)) })
				wg.Go(func() { created, createErr = f.create(id+":billing", "jobs") })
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
		})
	}
}

// Once a subscription is deleted nothing arrives in its queue any more, not even
// from a publish that was on its way.
func TestPublishMeetsTheDeletionOfASubscription(t *testing.T) {
	for store, shards := range fannedOn {
		t.Run(store, func(t *testing.T) {
			f := newFanned(t, shards, "audit")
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
		})
	}
}
