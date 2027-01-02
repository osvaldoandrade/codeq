package topics

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const keyPriority = "priority"

// Two priorities that a publisher of these tests may ask for. The ordered
// subscription has one of its own.
var (
	fanTiers     = map[string]any{"priorityTiers": []int{0, 5}}
	orderedAudit = map[string]any{"priorityTiers": []int{3}, "ordered": true}
)

// ofAccount are the fields of a message with the key "account-1". Every other one
// has a higher priority.
func ofAccount(i int) map[string]any {
	return map[string]any{"messageId": fmt.Sprintf("order-%d", i), "concurrencyKey": "account-1", keyPriority: i % 2 * 5}
}

func TestMessagesOfAKeyOverHTTP(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	want(s, t, http.StatusCreated, "", http.MethodPut, suite.TopicPath("orders"), suite.LimitedPolicy(fanTiers))
	addSubscription(s, t, http.StatusCreated, "audit", orderedAudit)
	addSubscription(s, t, http.StatusCreated, "billing", map[string]any{"maxInFlightPerKey": 2})
	const messages = 4
	for i := range messages {
		publish(s, t, ofAccount(i), "audit", "billing")
	}
	publish(s, t, map[string]any{"messageId": "other"}, "audit", "billing")

	// Billing runs two of a key at once, those with the higher priority first. What it
	// does is nothing to audit, which runs one after the other.
	suite.RequireSame(t, "the claims of billing", s.TakeAll(t, "orders:billing"), []string{"order-1:billing", "order-3:billing", "other:billing"})
	suite.RequireSame(t, "the claims of audit", s.TakeAll(t, "orders:audit"), []string{"order-0:audit", "other:audit"})
	s.ExpectStats(t, "orders:audit", map[string]any{"ready": messages - 1, "inFlight": 2, "parked": messages - 1})
	for i := range messages - 1 {
		waiting := s.LongPoll(t, 20, "orders:audit")
		s.Complete(t, fmt.Sprintf("order-%d:audit", i))
		suite.RequireDelivered(t, waiting, fmt.Sprintf("order-%d:audit", i+1))
	}
	stored := want(s, t, http.StatusOK, "", http.MethodGet, "/v1/codeq/tasks/order-0:billing", nil)
	if stored.Body["concurrencyKey"] != "account-1" {
		t.Errorf("a copy without the key of its message: %s", stored.Raw)
	}
}

// With several shards the ID of a copy and its key ask for two of them.
func TestKeyOfAMessageNeedsASingleShard(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 4)
	subscribe(s, t, nil, "audit", "billing")
	for name, fields := range map[string]map[string]any{"named": {"messageId": "order-1"}, "unnamed": {}} {
		fields["concurrencyKey"] = "account-1"
		r := want(s, t, http.StatusBadRequest, domain.ErrInvalidRequest.Code, http.MethodPost, suite.PublishPath("orders"), message(fields))
		if !strings.Contains(r.Raw, "more than one shard") {
			t.Errorf("a %s message with a key: %s", name, r.Raw)
		}
	}
	for _, queue := range []string{"orders:billing", "orders:audit"} {
		expectTasks(s, t, queue, map[string]int{}, "every publish was refused")
	}
	publish(s, t, map[string]any{"messageId": "order-1"}, "audit", "billing")
}

// It does not matter which node takes the publishes, nor who leads meanwhile.
func TestOrderOfMessagesAcrossALeaderChange(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed()
	leader := c.WaitLeaderOfAll(suite.WakeupTimeout)
	c.Expect(c.Call(leader, http.MethodPut, suite.TopicPath("orders"), "dev-token", suite.LimitedPolicy(fanTiers), nil), http.StatusCreated, "", "topic")
	c.Expect(c.Call(leader, http.MethodPut, suite.SubscriptionPath("orders", "audit"), "dev-token", suite.LimitedPolicy(orderedAudit), nil), http.StatusCreated, "", "subscription")
	const each = 6
	for i := range each {
		publishOn(c, i%3, ofAccount(i), "audit")
	}
	if first := c.Take(leader, "orders:audit"); first != "order-0:audit" {
		t.Fatalf("the first claim got %q", first)
	}

	c.Nodes[leader].Close()
	next := c.WaitLeaderOfAll(suite.WakeupTimeout)
	left := append(c.Others(next), next)
	for i := range each {
		publishOn(c, left[i%len(left)], ofAccount(each+i), "audit")
	}
	for i := range 2*each - 1 {
		if early := c.Take(next, "orders:audit"); early != "" {
			t.Fatalf("%q came before order-%d was finished", early, i)
		}
		c.Complete(next, fmt.Sprintf("order-%d:audit", i))
		if got, want := c.Take(next, "orders:audit"), fmt.Sprintf("order-%d:audit", i+1); got != want {
			t.Fatalf("after order-%d comes %q, want %s", i, got, want)
		}
	}
}
