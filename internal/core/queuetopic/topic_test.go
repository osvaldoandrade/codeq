package queuetopic

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	testDeadLetter       = "events-dlq"
	testEventsTopic      = "events"
	testPaymentsTenant   = "payments"
	testPhysicalTopicID  = "payments.events"
	testFieldDeadLetter  = "deadLetterTopicRef"
	testFieldMaxAttempts = "maxAttempts"
	testFieldMaxConsumer = "maxConsumers"
	testFieldPriority    = "priorityTiers"
	testFieldRetention   = "retentionSeconds"
	testFieldTopicName   = "topicName"
)

func TestNewNormalizesValidTopic(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 20, 12, 30, 0, 0, time.FixedZone("local", -3*60*60))
	policy := Policy{
		PriorityTiers:      []int{5, 1, 3},
		MaxAttempts:        5,
		DeadLetterTopicRef: "payments-events-dlq",
		RetentionSeconds:   3600,
		MaxConsumers:       20,
	}

	topic, err := New("payments", "payments-events", policy, now)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if topic.TopicID != "payments.payments-events" {
		t.Fatalf("TopicID = %q", topic.TopicID)
	}
	if got := topic.Policy.PriorityTiers; len(got) != 3 || got[0] != 1 || got[1] != 3 || got[2] != 5 {
		t.Fatalf("PriorityTiers = %v", got)
	}
	if !topic.CreatedAt.Equal(now) || topic.CreatedAt.Location() != time.UTC || !topic.UpdatedAt.Equal(now) {
		t.Fatalf("timestamps = %s / %s", topic.CreatedAt, topic.UpdatedAt)
	}
	if policy.PriorityTiers[0] != 5 {
		t.Fatal("New() mutated the caller's priority slice")
	}
	if !SamePolicy(topic.Policy, topic.Policy) {
		t.Fatal("SamePolicy() = false for identical policies")
	}
	changed := topic.Policy
	changed.MaxConsumers++
	if SamePolicy(topic.Policy, changed) {
		t.Fatal("SamePolicy() = true after policy change")
	}
}

func TestWithDefaultsFillsOnlyWhatThePolicyLeavesOpen(t *testing.T) {
	t.Parallel()
	server := Policy{MaxAttempts: 5, RetentionSeconds: DefaultRetentionSeconds}
	if got := (Policy{}).WithDefaults(server); got.MaxAttempts != 5 || got.RetentionSeconds != 86400 {
		t.Errorf("a queue without a topic works under %+v", got)
	}
	if got := (Policy{DLQRetentionSeconds: 60}).WithDefaults(Policy{DLQRetentionSeconds: DefaultDLQRetentionSeconds}); got.DLQRetentionSeconds != 60 {
		t.Errorf("a default replaced the retention of dead letters: %+v", got)
	}
	if got := (Policy{}).WithDefaults(Policy{DLQRetentionSeconds: DefaultDLQRetentionSeconds}); got.DLQRetentionSeconds != 14*86400 {
		t.Errorf("dead letters of a queue without a topic are kept %d seconds", got.DLQRetentionSeconds)
	}
	topic := Policy{PriorityTiers: []int{3}, MaxAttempts: 10, DeadLetterTopicRef: testDeadLetter, RetentionSeconds: 60, MaxConsumers: 2, AbsoluteExpiry: true}
	if got := topic.WithDefaults(server); !SamePolicy(got, topic) {
		t.Errorf("a default replaced what the topic sets: %+v", got)
	}
	topic.RetentionSeconds = 0
	if got := topic.WithDefaults(server); got.MaxAttempts != 10 || got.RetentionSeconds != 86400 || topic.RetentionSeconds != 0 {
		t.Errorf("a topic without a retention works under %+v and is now %+v", got, topic)
	}
	// Restrictions and features come from a topic only.
	server = topic
	if got := (Policy{}).WithDefaults(server); got.PriorityTiers != nil || got.DeadLetterTopicRef != "" || got.MaxConsumers != 0 || got.AbsoluteExpiry {
		t.Errorf("a queue without a topic is restricted: %+v", got)
	}
}

func TestNewRejectsInvalidContracts(t *testing.T) {
	t.Parallel()
	valid := Policy{PriorityTiers: []int{0, 3}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter}
	tests := []struct {
		name      string
		tenantID  string
		topicName string
		policy    Policy
		field     string
	}{
		{name: "tenant", tenantID: "P", topicName: testEventsTopic, policy: valid, field: "tenantId"},
		{name: "topic pattern", tenantID: testPaymentsTenant, topicName: "bad/topic", policy: valid, field: testFieldTopicName},
		{name: "topic length", tenantID: testPaymentsTenant, topicName: strings.Repeat("a", 137), policy: valid, field: testFieldTopicName},
		{name: "no priorities", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter}, field: testFieldPriority},
		{name: "too many priorities", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter}, field: testFieldPriority},
		{name: "priority range", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{11}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter}, field: testFieldPriority},
		{name: "duplicate priority", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1, 1}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter}, field: testFieldPriority},
		{name: "attempts low", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, DeadLetterTopicRef: testDeadLetter}, field: testFieldMaxAttempts},
		{name: "attempts high", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, MaxAttempts: 101, DeadLetterTopicRef: testDeadLetter}, field: testFieldMaxAttempts},
		{name: "dlq pattern", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, MaxAttempts: 5, DeadLetterTopicRef: "bad.topic"}, field: testFieldDeadLetter},
		{name: "dlq length", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, MaxAttempts: 5, DeadLetterTopicRef: strings.Repeat("a", 64)}, field: testFieldDeadLetter},
		{name: "dlq self", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, MaxAttempts: 5, DeadLetterTopicRef: testEventsTopic}, field: testFieldDeadLetter},
		{name: "retention low", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter, RetentionSeconds: -1}, field: testFieldRetention},
		{name: "retention high", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter, RetentionSeconds: 2147483647 + 1}, field: testFieldRetention},
		{name: "consumers low", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter, MaxConsumers: -1}, field: testFieldMaxConsumer},
		{name: "consumers high", tenantID: testPaymentsTenant, topicName: testEventsTopic, policy: Policy{PriorityTiers: []int{1}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter, MaxConsumers: 10001}, field: testFieldMaxConsumer},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.tenantID, tt.topicName, tt.policy, time.Now())
			var validation *ValidationError
			if !errors.As(err, &validation) || validation.Field != tt.field {
				t.Fatalf("error = %#v, want ValidationError for %s", err, tt.field)
			}
			if validation.Error() == "" {
				t.Fatal("ValidationError.Error() is empty")
			}
		})
	}
}

// Each typed error is, through any wrapping, the domain error a client gets:
// its code, with its own text as the message.
func TestTypedErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want *domain.Error
	}{
		{&ValidationError{Field: testFieldTopicName, Message: "must be a DNS label"}, domain.ErrValidationFailed},
		{&NotFoundError{TopicID: testPhysicalTopicID}, domain.ErrNotFound},
		{&NotFoundError{TopicID: "payments.cs.invoke", QueueOnly: true}, domain.ErrNotFound},
		{&ConflictError{TopicID: testPhysicalTopicID}, domain.ErrTopicInUse},
		{&UnavailableError{Reason: "replication disabled"}, domain.ErrFeatureUnavailable},
	} {
		told := domain.AsError(fmt.Errorf("upsert: %w", tc.err))
		if told.Code != tc.want.Code || told.Message != tc.err.Error() || told.Message == "" {
			t.Fatalf("%T tells a client %v, want the code %s with its own text", tc.err, told, tc.want.Code)
		}
	}
	if there, queueOnly := (&NotFoundError{TopicID: "a.b"}).Error(), (&NotFoundError{TopicID: "a.b", QueueOnly: true}).Error(); there == queueOnly || !strings.Contains(queueOnly, "policy of a queue only") {
		t.Fatalf("a topic that is not there says %q, one that takes no messages %q", there, queueOnly)
	}
	if !TakesMessages("events") || TakesMessages("cs.invoke") || TakesMessages("") {
		t.Fatal("TakesMessages() does not follow the rule of a label")
	}
	if got := (&ValidationError{Field: testFieldTopicName}).InvalidField(); got != testFieldTopicName {
		t.Fatalf("InvalidField() = %q", got)
	}
	if got := PhysicalID("payments", "events"); got != "payments.events" {
		t.Fatalf("PhysicalID() = %q", got)
	}
}

// Tasks of a topic are created under its physical ID, so every topic that can
// exist has an ID that is a valid command, and a name that is not a valid
// command is no topic.
func TestEveryTopicNameIsAValidCommand(t *testing.T) {
	t.Parallel()
	longest := strings.Repeat("a", 63)
	for _, tenant := range []string{"ab", "acme-eu-1", longest} {
		for _, name := range []string{"a", "0", "events", "a-1", longest, "cs.invoke", "a_b:c@d+e", strings.Repeat("b", 136)} {
			if err := ValidateIdentity(tenant, name); err != nil {
				t.Fatalf("%s/%s: %v", tenant, name, err)
			}
			for _, command := range []string{name, PhysicalID(tenant, name)} {
				if !domain.ValidCommand(domain.Command(command)) {
					t.Errorf("%q names a topic and is no valid command", command)
				}
			}
		}
	}
	for _, name := range []string{"", "a/b", "a b", "-a", "\u00e9", strings.Repeat("a", 201)} {
		if domain.ValidCommand(domain.Command(name)) {
			t.Fatalf("%q is a valid command; this test is about the others", name)
		}
		var refused *ValidationError
		if err := ValidateIdentity("acme", name); !errors.As(err, &refused) || refused.Field != testFieldTopicName {
			t.Errorf("topic %q: %v, want topicName refused", name, err)
		}
	}
}

// A topic is the policy of the queue with its name, so it may have the name of
// any queue: that of a command in lower case. Only a label takes messages.
func TestATopicMayHaveTheNameOfAQueue(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"cs.invoke", "a.b.c", "send_mail", "mail@eu", "a+b", "events:billing:eu", "events:", "v1.orders-eu", "payments", "payments-events", strings.Repeat("a", 136)} {
		if err := ValidateIdentity(testPaymentsTenant, name); err != nil {
			t.Errorf("topic %q: %v", name, err)
		}
		if _, err := New(testPaymentsTenant, name, Policy{PriorityTiers: []int{0}, MaxAttempts: 5}, time.Now()); err != nil {
			t.Errorf("a policy for %q: %v", name, err)
		}
	}
	for name, why := range map[string]string{
		"Cs.Invoke":              "lower case",
		"cs/invoke":              "lower case",
		".invoke":                "lower case",
		"":                       "lower case",
		strings.Repeat("a", 137): "1 to 136 characters",
		"events:billing":         "subscription's queue",
		"payments.events":        "starts with the tenant",
		"payments.a:b":           "starts with the tenant",
	} {
		var refused *ValidationError
		if err := ValidateIdentity(testPaymentsTenant, name); !errors.As(err, &refused) || refused.Field != testFieldTopicName || !strings.Contains(refused.Message, why) {
			t.Errorf("topic %q: %v, want topicName refused because of %q", name, err, why)
		}
	}
	// What starts with another tenant is a name like any other.
	if err := ValidateIdentity("acme", "payments.events"); err != nil {
		t.Errorf("payments.events in another tenant: %v", err)
	}
}

func TestOnlyALabelTakesMessages(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a", "events", "payments-events", strings.Repeat("a", 63)} {
		if err := ValidateMessageTopic(testPaymentsTenant, name); err != nil {
			t.Errorf("topic %q: %v", name, err)
		}
	}
	for _, name := range []string{"cs.invoke", "send_mail", "events:billing", "Events", strings.Repeat("a", 64), ""} {
		var refused *ValidationError
		if err := ValidateMessageTopic(testPaymentsTenant, name); !errors.As(err, &refused) || refused.Field != testFieldTopicName || !strings.Contains(refused.Message, "DNS label") {
			t.Errorf("topic %q: %v, want topicName refused as no label", name, err)
		}
	}
	var refused *ValidationError
	if err := ValidateMessageTopic("P", testEventsTopic); !errors.As(err, &refused) || refused.Field != "tenantId" {
		t.Errorf("tenant P: %v, want tenantId refused", err)
	}
}
