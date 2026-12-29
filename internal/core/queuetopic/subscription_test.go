package queuetopic

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const testSubscription = "billing"

func subscriptionPolicy() Policy {
	return Policy{PriorityTiers: []int{5, 0}, MaxAttempts: 3, DeadLetterTopicRef: testDeadLetter}
}

func newTestSubscription(t *testing.T, filter *Filter) Subscription {
	t.Helper()
	sub, err := NewSubscription(testPaymentsTenant, testEventsTopic, testSubscription, subscriptionPolicy(), filter, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func TestNewSubscriptionNormalizes(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.FixedZone("local", -3*60*60))
	policy := subscriptionPolicy()
	pairs := map[string]string{"region": "eu"}
	sub, err := NewSubscription(testPaymentsTenant, testEventsTopic, testSubscription, policy, &Filter{Metadata: pairs}, now)
	if err != nil {
		t.Fatal(err)
	}
	if sub.TenantID != testPaymentsTenant || sub.TopicName != testEventsTopic || sub.Name != testSubscription || sub.Command != "events:billing" {
		t.Fatalf("identity: %+v", sub)
	}
	if !slices.Equal(sub.Policy.PriorityTiers, []int{0, 5}) || policy.PriorityTiers[0] != 5 {
		t.Fatalf("tiers %v, those of the caller %v", sub.Policy.PriorityTiers, policy.PriorityTiers)
	}
	if !sub.CreatedAt.Equal(now) || sub.CreatedAt.Location() != time.UTC || !sub.UpdatedAt.Equal(now) {
		t.Fatalf("timestamps %s and %s", sub.CreatedAt, sub.UpdatedAt)
	}
	pairs["region"] = "us"
	if sub.Filter.Metadata["region"] != "eu" {
		t.Fatal("the filter is still the map of the caller")
	}
	for name, empty := range map[string]*Filter{"none": nil, "empty": {}, "no pairs": {Metadata: map[string]string{}}} {
		if got := newTestSubscription(t, empty); got.Filter != nil {
			t.Errorf("%s: kept as %+v", name, got.Filter)
		}
	}
}

// A subscription may send its dead letters to any topic. The names of topics
// and of subscriptions do not meet, so none of them can be its own.
func TestSubscriptionNamesAnyDeadLetterTopic(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{testEventsTopic, testSubscription, testDeadLetter} {
		policy := subscriptionPolicy()
		policy.DeadLetterTopicRef = ref
		if _, err := NewSubscription(testPaymentsTenant, testEventsTopic, testSubscription, policy, nil, time.Now()); err != nil {
			t.Errorf("dead letters to %q: %v", ref, err)
		}
	}
}

func TestNewSubscriptionRefuses(t *testing.T) {
	t.Parallel()
	now := time.Now()
	floor := now.Add(-time.Hour)
	for _, tc := range []struct {
		name                string
		tenant, topic, give string
		policy              func(*Policy)
		filter              map[string]string
		field               string
	}{
		{name: "tenant", tenant: "P", field: fieldTenantID},
		{name: "topic", topic: "bad.topic", field: testFieldTopicName},
		{name: "a topic that is a subscription", topic: "events:billing", field: testFieldTopicName},
		{name: "upper case", give: "Billing", field: fieldSubscriptionName},
		{name: "separator", give: "a:b", field: fieldSubscriptionName},
		{name: "length", give: strings.Repeat("a", 64), field: fieldSubscriptionName},
		{name: "attempts", policy: func(p *Policy) { p.MaxAttempts = 0 }, field: testFieldMaxAttempts},
		{name: "tiers", policy: func(p *Policy) { p.PriorityTiers = nil }, field: testFieldPriority},
		{name: "a dead-letter topic that is a subscription", policy: func(p *Policy) { p.DeadLetterTopicRef = "events:billing" }, field: testFieldDeadLetter},
		{name: "absolute expiry", policy: func(p *Policy) { p.AbsoluteExpiry, p.RetentionSeconds = true, 60 }, field: fieldAbsoluteExpiry},
		{name: "visibility floor", policy: func(p *Policy) { p.VisibilityFloor = &floor }, field: fieldVisibilityFloor},
		{name: "filter key", filter: map[string]string{"a b": "1"}, field: fieldFilterMetadata},
		{name: "filter value", filter: map[string]string{"a": strings.Repeat("x", 257)}, field: fieldFilterMetadata},
		{name: "a pair that no publisher can set", filter: map[string]string{"codeq.a": "1"}, field: fieldFilterMetadata},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			policy := subscriptionPolicy()
			if tc.policy != nil {
				tc.policy(&policy)
			}
			tenant, topic, name := testPaymentsTenant, testEventsTopic, testSubscription
			for _, given := range []struct {
				value string
				into  *string
			}{{tc.tenant, &tenant}, {tc.topic, &topic}, {tc.give, &name}} {
				if given.value != "" {
					*given.into = given.value
				}
			}
			_, err := NewSubscription(tenant, topic, name, policy, &Filter{Metadata: tc.filter}, now)
			var refused *ValidationError
			if !errors.As(err, &refused) || refused.Field != tc.field || refused.Message == "" {
				t.Fatalf("error %v, want %s refused", err, tc.field)
			}
		})
	}
}

// Every subscription has a queue whose command a client may create and claim
// tasks under, and which reads back as this subscription and nothing else.
func TestSubscriptionCommand(t *testing.T) {
	t.Parallel()
	longest := strings.Repeat("a", 63)
	for _, topic := range []string{"a", "events", longest} {
		for _, name := range []string{"0", "bill-ing", longest} {
			command := SubscriptionCommand(topic, name)
			for _, valid := range []domain.Command{command, domain.Command(PhysicalID(testPaymentsTenant, string(command)))} {
				if !domain.ValidCommand(valid) {
					t.Errorf("%q is no valid command", valid)
				}
			}
			if gotTopic, gotName, ok := SplitSubscription(string(command)); !ok || gotTopic != topic || gotName != name {
				t.Errorf("%q is read as %q and %q, %v", command, gotTopic, gotName, ok)
			}
		}
	}
	for _, queue := range []string{"", "events", ":", "events:", ":billing", "events:billing:eu", "Events:billing", "events:Billing", "acme.events:billing", "a b:c"} {
		if topic, name, ok := SplitSubscription(queue); ok || topic != "" || name != "" {
			t.Errorf("%q is read as the subscription %q of %q", queue, name, topic)
		}
	}
}

func TestSubscriptionAccepts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		filter, metadata map[string]string
		want             bool
	}{
		{"no filter", nil, map[string]string{"a": "1"}, true},
		{"no filter, no metadata", nil, nil, true},
		{"the pair and others", map[string]string{"a": "1"}, map[string]string{"a": "1", "b": "2"}, true},
		{"all pairs", map[string]string{"a": "1", "b": "2"}, map[string]string{"a": "1", "b": "2"}, true},
		{"one of two pairs", map[string]string{"a": "1", "b": "2"}, map[string]string{"a": "1"}, false},
		{"another value", map[string]string{"a": "1"}, map[string]string{"a": "10"}, false},
		{"another case", map[string]string{"a": "x"}, map[string]string{"a": "X"}, false},
		{"no metadata", map[string]string{"a": "1"}, nil, false},
		{"an empty value", map[string]string{"a": ""}, map[string]string{"a": ""}, true},
		{"an empty value is not a missing one", map[string]string{"a": ""}, map[string]string{"b": ""}, false},
	} {
		if got := newTestSubscription(t, &Filter{Metadata: tc.filter}).Accepts(tc.metadata); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSameSubscription(t *testing.T) {
	t.Parallel()
	base := newTestSubscription(t, &Filter{Metadata: map[string]string{"a": "1"}})
	same := newTestSubscription(t, &Filter{Metadata: map[string]string{"a": "1"}})
	same.Version, same.UpdatedAt = 7, same.UpdatedAt.Add(time.Hour)
	if !SameSubscription(base, same) {
		t.Error("the version and the time make a difference")
	}
	attempts := base
	attempts.Policy.MaxAttempts++
	for name, other := range map[string]Subscription{
		"policy":       attempts,
		"filter value": newTestSubscription(t, &Filter{Metadata: map[string]string{"a": "2"}}),
		"no filter":    newTestSubscription(t, nil),
	} {
		if SameSubscription(base, other) || SameSubscription(other, base) {
			t.Errorf("another %s passes for the same", name)
		}
	}
}

// The task path asks for the policy of a queue as for that of a topic.
func TestSubscriptionQueue(t *testing.T) {
	t.Parallel()
	sub := newTestSubscription(t, nil)
	sub.Version = 4
	queue := sub.Queue()
	if queue.TopicID != "payments.events:billing" || queue.TenantID != testPaymentsTenant || queue.TopicName != "events:billing" ||
		queue.Version != 4 || !SamePolicy(queue.Policy, sub.Policy) || !queue.CreatedAt.Equal(sub.CreatedAt) || !queue.UpdatedAt.Equal(sub.UpdatedAt) {
		t.Fatalf("the queue is %+v", queue)
	}
}

func TestCheckSubscribable(t *testing.T) {
	t.Parallel()
	topic, err := New(testPaymentsTenant, testEventsTopic, subscriptionPolicy(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := topic.CheckSubscribable(); err != nil {
		t.Fatalf("a topic is refused: %v", err)
	}
	topic.Policy.AbsoluteExpiry = true
	var refused *ValidationError
	if err := topic.CheckSubscribable(); !errors.As(err, &refused) || refused.Field != testFieldTopicName {
		t.Fatalf("a topic with absolute expiry: %v", err)
	}
}

// The filter stands next to the fields of the policy in the body of a request,
// and the stored record keeps the two apart.
func TestSubscriptionRecord(t *testing.T) {
	t.Parallel()
	sub := newTestSubscription(t, &Filter{Metadata: map[string]string{"region": "eu"}})
	sub.Version = 1
	sub.CreatedAt = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	sub.UpdatedAt = sub.CreatedAt
	body, err := json.Marshal(sub)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"tenantId":"payments","topicName":"events","name":"billing","command":"events:billing",` +
		`"policy":{"priorityTiers":[0,5],"maxAttempts":3,"deadLetterTopicRef":"events-dlq"},"filter":{"metadata":{"region":"eu"}},` +
		`"version":1,"createdAt":"2026-12-25T12:00:00Z","updatedAt":"2026-12-25T12:00:00Z"}`
	if string(body) != want {
		t.Fatalf("stored as\n%s\nwant\n%s", body, want)
	}
	var read Subscription
	if err := json.Unmarshal(body, &read); err != nil || !SameSubscription(sub, read) || read.Command != sub.Command {
		t.Fatalf("read back as %+v, %v", read, err)
	}
}

func TestSubscriptionErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want *domain.Error
	}{
		{&SubscribedError{TopicID: testPhysicalTopicID}, domain.ErrTopicInUse},
		{&SubscriptionNotFoundError{TopicID: testPhysicalTopicID, Name: testSubscription}, domain.ErrNotFound},
		{&SubscriptionInUseError{TopicID: testPhysicalTopicID, Name: testSubscription}, domain.ErrSubscriptionInUse},
		{&SubscriptionInUseError{TopicID: testPhysicalTopicID, Name: testSubscription, Purging: true}, domain.ErrSubscriptionInUse},
	} {
		told := domain.AsError(fmt.Errorf("delete: %w", tc.err))
		if told.Code != tc.want.Code || told.Message != tc.err.Error() || !strings.Contains(told.Message, testPhysicalTopicID) {
			t.Errorf("%T tells a client %v, want the code %s with its own text", tc.err, told, tc.want.Code)
		}
	}
	first, repeat := &SubscriptionInUseError{Name: "a"}, &SubscriptionInUseError{Name: "a", Purging: true}
	if first.Error() == repeat.Error() {
		t.Error("a purge that has to go on reads like one that was not asked for")
	}
}
