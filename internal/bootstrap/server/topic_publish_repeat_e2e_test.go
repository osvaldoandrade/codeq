package server

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"testing"
)

// A repeat of a publish after the subscriptions that got the message are deleted
// (#1005), through the whole server.

// shardFor is where a store with that many shards keeps the task with an ID.
func shardFor(id string, shards int) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	return int(h.Sum64() % uint64(shards)) // #nosec G115 -- modulo bounds the shard index.
}

// A message is known by its tasks, whatever subscriptions its topic has by then.
// These are the six steps of the issue: the only subscription that got a message is
// deleted, and the repeat gets the first answer; another subscription comes, and the
// repeat gives it nothing. Then the same with two subscriptions, of which the one is
// deleted whose task was stored last: with several shards nothing on the shard of the
// other one says that it was stored.
func TestRepeatedPublishAfterItsSubscriptionsAreDeleted(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			remove := func(subscription string) {
				t.Helper()
				s.want(t, http.StatusNoContent, "", http.MethodDelete, subscriptionPath(fanTopic, subscription)+confirmDelete, nil)
			}
			order := map[string]any{keyMessageID: "order-1"}

			s.subscribe(t, nil, fanBilling)
			s.publish(t, order, fanBilling)
			s.complete(t, s.take(t, fanQueue))
			remove(fanBilling)
			s.publish(t, order, fanBilling)
			s.addSubscription(t, http.StatusCreated, fanAudit, nil)
			s.publish(t, order, fanBilling)
			s.expectTasks(t, fanAuditQueue, map[string]int{}, "audit came after the message")
			s.want(t, http.StatusNotFound, "", http.MethodGet, pathTasks+"/order-1:"+fanAudit, nil)

			other := map[string]any{keyMessageID: "order-1", keyPayload: map[string]any{"another": "message"}}
			if refused := s.want(t, http.StatusConflict, codeTaskID, http.MethodPost, publishPath(fanTopic), other); refused.body[keyMessageID] != "order-1" {
				t.Fatalf("another message with the ID: %s", refused.raw)
			}

			s.addSubscription(t, http.StatusCreated, fanSearch, nil)
			second := "order-2"
			for n := 3; shards > 1 && shardFor(second+":"+fanSearch, shards) <= shardFor(second+":"+fanAudit, shards); n++ {
				second = fmt.Sprintf("order-%d", n)
			}
			next := map[string]any{keyMessageID: second}
			s.publish(t, next, fanAudit, fanSearch)
			s.complete(t, s.take(t, fanSearchQueue))
			remove(fanSearch)
			s.publish(t, next, fanAudit, fanSearch)
			s.expectTasks(t, fanAuditQueue, map[string]int{keyReady: 1}, "audit has the second message once")

			// The ID of a message is free when its last task is gone.
			s.want(t, http.StatusNoContent, "", http.MethodDelete, pathAdminTask("order-1:"+fanBilling), nil) // as its retention does
			s.publish(t, order, fanAudit)
			s.expectTasks(t, fanAuditQueue, map[string]int{keyReady: 2}, "the first message is a new one for audit")

			// A subscription that is deleted with the tasks that wait for it takes
			// them along, and that frees the ID as well.
			third := map[string]any{keyMessageID: "refund-1"}
			s.publish(t, third, fanAudit)
			s.want(t, http.StatusNoContent, "", http.MethodDelete, subscriptionPath(fanTopic, fanAudit)+confirmDelete+"&purge=true", nil)
			s.addSubscription(t, http.StatusCreated, fanSearch, nil)
			s.publish(t, third, fanSearch)
			s.expectTasks(t, fanSearchQueue, map[string]int{keyReady: 1}, "the third message is a new one for search")
		})
	}
}
