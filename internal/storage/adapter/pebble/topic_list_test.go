package pebble

import (
	"context"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

func TestTopicsReturnsTheTopicsOfEveryTenant(t *testing.T) {
	db := openTestDB(t)
	store := NewTopicStore(db)
	policy := queuetopic.Policy{PriorityTiers: []int{1}, MaxAttempts: 3, DeadLetterTopicRef: "dead"}
	for _, id := range [][2]string{{"acme", "events"}, {"acme", "orders"}, {"globex", "events"}} {
		topic, err := queuetopic.New(id[0], id[1], policy, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := store.Upsert(context.Background(), topic); err != nil {
			t.Fatal(err)
		}
	}
	// One entry nobody can read does not hide the others.
	if err := db.Set([]byte(topicKeyPrefix+"acme.broken"), []byte("{not json")); err != nil {
		t.Fatal(err)
	}
	topics, err := db.Topics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, topic := range topics {
		got = append(got, topic.TopicID)
	}
	if len(got) != 3 || got[0] != "acme.events" || got[1] != "acme.orders" || got[2] != "globex.events" {
		t.Fatalf("topics = %v", got)
	}
}
