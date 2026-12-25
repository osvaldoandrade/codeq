package pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var serverPolicy = queuetopic.Policy{MaxAttempts: 5, RetentionSeconds: queuetopic.DefaultRetentionSeconds, DLQRetentionSeconds: queuetopic.DefaultDLQRetentionSeconds}

// syncCommits makes db durable, as a topic for tasks with a deadline wants it.
func syncCommits(db *DB) { db.fsyncOnCommit = true }

func TestPolicyFor(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	db.SetPolicyDefaults(serverPolicy)
	enforced := false
	db.SetPolicyEnforcement(func() bool { return enforced })
	if got, err := db.policyFor(ctx, "events", "acme"); err != nil || got.hasTopic || got.MaxAttempts != 5 {
		t.Fatalf("without a catalog: %+v err=%v", got, err)
	}
	store := NewTopicStore(db)
	db.SetTopicPolicyReader(store)
	storeTopic(t, store, namedTopic(t, "acme", "events", queuetopic.Policy{PriorityTiers: []int{3}, MaxAttempts: 10}))
	storeTopic(t, store, namedTopic(t, "acme", "short", queuetopic.Policy{PriorityTiers: []int{3}, MaxAttempts: 1, RetentionSeconds: 60, DLQRetentionSeconds: 90}))
	syncCommits(db)
	storeTopic(t, store, namedTopic(t, "acme", "logs", queuetopic.Policy{PriorityTiers: []int{3}, MaxAttempts: 7, RetentionSeconds: 60, AbsoluteExpiry: true}))
	for _, tc := range []struct {
		tenant   string
		cmd      domain.Command
		hasTopic bool
		// what applies when policies are enforced, and before
		attempts, retention, dead int
		absolute                  bool
		attemptsBefore, before    int
		absoluteBefore            bool
	}{
		{"acme", "events", true, 10, 86400, 1209600, false, 5, 86400, false},
		{"acme", "acme.events", true, 10, 86400, 1209600, false, 5, 86400, false},
		{"acme", "short", true, 1, 60, 90, false, 5, 86400, false},
		{"acme", "logs", true, 7, 60, 1209600, true, 5, 60, true},
		{"acme", "ordinary", false, 5, 86400, 1209600, false, 5, 86400, false},
		{"acme", "acme.", false, 5, 86400, 1209600, false, 5, 86400, false},
		{"other", "events", false, 5, 86400, 1209600, false, 5, 86400, false},
		{"", "events", false, 5, 86400, 1209600, false, 5, 86400, false},
		// The same queues, whose keys are in lower case. The rules of absolute
		// expiry were never looked up for them.
		{"acme", "EVENTS", true, 10, 86400, 1209600, false, 5, 86400, false},
		{"acme", "acme.Short", true, 1, 60, 90, false, 5, 86400, false},
		{"acme", "LOGS", true, 7, 60, 1209600, false, 5, 86400, false},
	} {
		enforced = true
		got, err := db.policyFor(ctx, tc.cmd, tc.tenant)
		if err != nil || got.hasTopic != tc.hasTopic || got.MaxAttempts != tc.attempts || got.RetentionSeconds != tc.retention || got.DLQRetentionSeconds != tc.dead || got.AbsoluteExpiry != tc.absolute {
			t.Errorf("%s of %q, enforced: %+v err=%v", tc.cmd, tc.tenant, got, err)
		}
		enforced = false
		got, err = db.policyFor(ctx, tc.cmd, tc.tenant)
		if err != nil || got.PriorityTiers != nil || got.MaxAttempts != tc.attemptsBefore || got.RetentionSeconds != tc.before || got.AbsoluteExpiry != tc.absoluteBefore {
			t.Errorf("%s of %q, before: %+v err=%v", tc.cmd, tc.tenant, got, err)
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
