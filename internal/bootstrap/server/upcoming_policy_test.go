package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

type listedTopics struct {
	topics []queuetopic.Topic
	err    error
}

func (l listedTopics) Topics(context.Context) ([]queuetopic.Topic, error) { return l.topics, l.err }

// announced returns the fields of each line that names a topic, and the count
// of the topics that got no line of their own.
func announced(t *testing.T, topics topicLister) (lines map[string]string, more int, raw string) {
	t.Helper()
	var out bytes.Buffer
	announcePolicyEnforcement(context.Background(), slog.New(slog.NewJSONHandler(&out, nil)), topics, 5)
	lines = map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var entry struct {
			Event, TenantID, Topic, Fields string
			More                           int
		}
		if json.Unmarshal([]byte(line), &entry) != nil || entry.Event != "codeq_upcoming_topic_policy" {
			continue
		}
		if entry.Topic != "" {
			lines[entry.TenantID+"."+entry.Topic] = entry.Fields
		}
		more += entry.More
	}
	return lines, more, out.String()
}

func storedTopic(tenant, name string, change func(*queuetopic.Policy)) queuetopic.Topic {
	policy := queuetopic.Policy{PriorityTiers: []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, MaxAttempts: 5, DeadLetterTopicRef: name + "-dlq"}
	if change != nil {
		change(&policy)
	}
	return queuetopic.Topic{TopicID: queuetopic.PhysicalID(tenant, name), TenantID: tenant, TopicName: name, Policy: policy}
}

func TestPolicyEnforcementIsAnnouncedPerTopic(t *testing.T) {
	lines, more, raw := announced(t, listedTopics{topics: []queuetopic.Topic{
		storedTopic("acme", "quiet", nil),
		storedTopic("acme", "events", func(p *queuetopic.Policy) { p.MaxAttempts, p.MaxConsumers = 10, 3 }),
		storedTopic("acme", "orders", nil),
		storedTopic("acme", "orders-dlq", nil),
		// The dead-letter topic of the other tenant is not this one's.
		storedTopic("globex", "orders", nil),
	}})
	want := map[string]string{"acme.events": "maxAttempts,maxConsumers", "acme.orders": "deadLetterTopicRef"}
	if fmt.Sprint(lines) != fmt.Sprint(want) || more != 0 {
		t.Fatalf("announced %v and %d more, want %v\n%s", lines, more, want, raw)
	}
}

func TestPolicyAnnouncementIsBounded(t *testing.T) {
	var topics []queuetopic.Topic
	for i := range maxAnnouncedTopics + 7 {
		topics = append(topics, storedTopic("acme", fmt.Sprintf("t%03d", i), func(p *queuetopic.Policy) { p.MaxConsumers = 1 }))
	}
	if lines, more, _ := announced(t, listedTopics{topics: topics}); len(lines) != maxAnnouncedTopics || more != 7 {
		t.Fatalf("%d lines and %d more, want %d and 7", len(lines), more, maxAnnouncedTopics)
	}
}

func TestPolicyAnnouncementNeverStopsAStart(t *testing.T) {
	lines, more, raw := announced(t, listedTopics{err: errors.New("disk")})
	if len(lines) != 0 || more != 0 || !strings.Contains(raw, "disk") {
		t.Fatalf("a failed read must be logged and nothing else: %s", raw)
	}
}

// TestStoredTopicsAreAnnouncedAtTheNextStart reads what a server logs: the
// topics one start wrote are announced by the next.
func TestStoredTopicsAreAnnouncedAtTheNextStart(t *testing.T) {
	if os.Getenv(deprecationHelperEnv) != "" {
		cfg := newTopicPebbleConfig(t, t.TempDir()+"/pebble")
		cfg.LogLevel = levelOfWarnings
		for range 2 {
			app, err := NewApplication(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := app.Topics.Upsert(context.Background(), "acme", "events", topicTestPolicy(20)); err != nil {
				t.Fatal(err)
			}
			if err := app.TracingShutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		fmt.Println(deprecationDoneLog)
		return
	}
	warnings := loggedByChild(t, "topics", "codeq_upcoming_topic_policy")
	if len(warnings) != 1 || warnings[0].TenantID != "acme" || warnings[0].Level != "WARN" {
		t.Fatalf("two starts, the second with one topic, logged %+v", warnings)
	}
}
