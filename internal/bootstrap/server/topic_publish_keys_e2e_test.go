package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Messages with a concurrency key (ADR 0021, ADR 0025): the tasks of each
// subscription share the key among themselves, and an ordered subscription gets the
// messages of a key in the order in which their publishes were answered.

const keyPriority = "priority"

// Two priorities that a publisher of these tests may ask for. The ordered
// subscription has one of its own.
var (
	fanTiers     = map[string]any{logsPrioritiesKey: []int{0, 5}}
	orderedAudit = map[string]any{logsPrioritiesKey: []int{3}, keyOrdered: true}
)

// ofAccount are the fields of a message with the key "account-1". Every other one
// has a higher priority.
func ofAccount(i int) map[string]any {
	return map[string]any{keyMessageID: fmt.Sprintf("order-%d", i), keyConcurrencyKey: "account-1", keyPriority: i % 2 * 5}
}

func TestMessagesOfAKeyOverHTTP(t *testing.T) {
	s := startWakeupServer(t, 1)
	s.want(t, http.StatusCreated, "", http.MethodPut, topicPath(fanTopic), limitedPolicy(fanTiers))
	s.addSubscription(t, http.StatusCreated, fanAudit, orderedAudit)
	s.addSubscription(t, http.StatusCreated, fanBilling, map[string]any{keyPerKey: 2})
	const messages = 4
	for i := range messages {
		s.publish(t, ofAccount(i), fanAudit, fanBilling)
	}
	s.publish(t, map[string]any{keyMessageID: "other"}, fanAudit, fanBilling)

	// Billing runs two of a key at once, those with the higher priority first. What it
	// does is nothing to audit, which runs one after the other.
	requireSame(t, "the claims of billing", s.takeAll(t, fanQueue), []string{"order-1:billing", "order-3:billing", "other:billing"})
	requireSame(t, "the claims of audit", s.takeAll(t, fanAuditQueue), []string{"order-0:audit", "other:audit"})
	s.expectStats(t, fanAuditQueue, map[string]any{keyReady: messages - 1, keyInFlight: 2, keyParked: messages - 1})
	for i := range messages - 1 {
		waiting := s.longPoll(t, 20, fanAuditQueue)
		s.complete(t, fmt.Sprintf("order-%d:audit", i))
		requireDelivered(t, waiting, fmt.Sprintf("order-%d:audit", i+1))
	}
	stored := s.want(t, http.StatusOK, "", http.MethodGet, pathTasks+"/order-0:billing", nil)
	if stored.body[keyConcurrencyKey] != "account-1" {
		t.Errorf("a copy without the key of its message: %s", stored.raw)
	}
}

// With several shards the ID of a copy and its key ask for two of them.
func TestKeyOfAMessageNeedsASingleShard(t *testing.T) {
	s := startWakeupServer(t, 4)
	s.subscribe(t, nil, fanAudit, fanBilling)
	for name, fields := range map[string]map[string]any{"named": {keyMessageID: "order-1"}, "unnamed": {}} {
		fields[keyConcurrencyKey] = "account-1"
		r := s.want(t, http.StatusBadRequest, domain.ErrInvalidRequest.Code, http.MethodPost, publishPath(fanTopic), message(fields))
		if !strings.Contains(r.raw, "more than one shard") {
			t.Errorf("a %s message with a key: %s", name, r.raw)
		}
	}
	for _, queue := range []string{fanQueue, fanAuditQueue} {
		s.expectTasks(t, queue, map[string]int{}, "every publish was refused")
	}
	s.publish(t, map[string]any{keyMessageID: "order-1"}, fanAudit, fanBilling)
}

// It does not matter which node takes the publishes, nor who leads meanwhile.
func TestOrderOfMessagesAcrossALeaderChange(t *testing.T) {
	parallelCluster(t)
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	c.waitClusterVersion(clusterversion.Build().Max)
	leader := c.waitLeaderOfAll(wakeupTimeout)
	c.expect(c.call(leader, http.MethodPut, topicPath(fanTopic), fwdToken, limitedPolicy(fanTiers), nil), http.StatusCreated, "", "topic")
	c.expect(c.call(leader, http.MethodPut, subscriptionPath(fanTopic, fanAudit), fwdToken, limitedPolicy(orderedAudit), nil), http.StatusCreated, "", "subscription")
	const each = 6
	for i := range each {
		c.publish(i%3, ofAccount(i), fanAudit)
	}
	if first := c.take(leader, fanAuditQueue); first != "order-0:audit" {
		t.Fatalf("the first claim got %q", first)
	}

	c.nodes[leader].stop()
	next := c.waitLeaderOfAll(wakeupTimeout)
	left := append(c.others(next), next)
	for i := range each {
		c.publish(left[i%len(left)], ofAccount(each+i), fanAudit)
	}
	for i := range 2*each - 1 {
		if early := c.take(next, fanAuditQueue); early != "" {
			t.Fatalf("%q came before order-%d was finished", early, i)
		}
		c.complete(next, fmt.Sprintf("order-%d:audit", i))
		if got, want := c.take(next, fanAuditQueue), fmt.Sprintf("order-%d:audit", i+1); got != want {
			t.Fatalf("after order-%d comes %q, want %s", i, got, want)
		}
	}
}
