package pebble

import (
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ofAccount is a message with the concurrency key "account". Two tasks with it may
// run at once.
func ofAccount(id string, priority int) fanout.Message {
	m := message(id)
	m.Priority, m.ConcurrencyKey, m.ConcurrencyLimit = priority, "account", 2
	return m
}

// TestMessagesOfAKey: the tasks of each subscription share the key among
// themselves, so nothing that happens to one queue matters to the other. An ordered
// one delivers the messages in the order in which they were published, although a
// later one has a higher priority, and a new leader goes on where the old one was.
func TestMessagesOfAKey(t *testing.T) {
	db := openTestDB(t)
	leader := newWorldLeader(t, db)
	f := newFannedOver(t, []*DB{db}, 0)
	db.SetPolicyEnforcement(func() bool { return true })
	db.SetTopicPolicyReader(f.topics)
	for name, tiers := range map[string][]int{"audit": {3}, "billing": {0, 3}} {
		sub := subscriptionOf(t, "acme", name, 5, testNow)
		sub.Policy.MaxConsumers, sub.Policy.PriorityTiers, sub.Policy.Ordered = 0, tiers, name == "audit"
		storeSubscription(t, f.topics, sub)
	}
	results := NewResultRepository(db, time.UTC)
	expect := func(name string, want ...string) {
		t.Helper()
		for _, id := range want {
			task, _, err := f.tasks.Claim(t.Context(), "w", []domain.Command{domain.Command("events:" + name)}, 60, 10, 5, "acme")
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if task != nil {
				got = task.MessageID
			}
			if got != id {
				t.Fatalf("%s gets %q, want %q", name, got, id)
			}
		}
	}
	complete := func(name, id string) {
		t.Helper()
		if _, err := results.Finish(t.Context(), submissionBy("w", "acme", id+":"+name, domain.StatusCompleted)); err != nil {
			t.Fatal(err)
		}
	}

	f.publish(ofAccount("m-1", 0))
	f.publish(ofAccount("m-2", 3))
	f.publish(ofAccount("m-3", 0))
	expect("audit", "m-1", "")
	expect("billing", "m-2", "m-1", "")
	complete("audit", "m-1")
	expect("audit", "m-2", "")
	expect("billing", "")
	f.publish(message("without-a-key"))
	expect("audit", "without-a-key", "")

	leader.epoch.Add(1)
	expect("audit", "")
	f.publish(ofAccount("m-4", 3))
	complete("audit", "m-2")
	expect("audit", "m-3", "")
	complete("audit", "m-3")
	expect("audit", "m-4", "")
	complete("billing", "m-1")
	expect("billing", "m-4")
}

// TestKeyNeedsASingleShard: the ID of a copy says which shard it is on, and so does
// its key. A message without a key has no such trouble.
func TestKeyNeedsASingleShard(t *testing.T) {
	f := newFanned(t, 3)
	named, unnamed := ofAccount("m-1", 0), ofAccount("generated", 0)
	unnamed.Named = false
	f.refused(named, fanout.ErrKeyOnShards, "for nobody")
	f.subscribe("audit", nil)
	f.refused(named, fanout.ErrKeyOnShards, "with an ID that the publisher chose")
	f.refused(unnamed, fanout.ErrKeyOnShards, "with a generated ID")
	if _, err := f.publisher.Publish(t.Context(), named); !strings.Contains(err.Error(), "'concurrencyKey'") {
		t.Errorf("the publisher is told %v", err)
	}
	f.publish(message("m-1"))
}
