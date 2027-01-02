package topics

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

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
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			remove := func(subscription string) {
				t.Helper()
				want(t, s, http.StatusNoContent, "", http.MethodDelete, suite.SubscriptionPath("orders", subscription)+confirmDelete, nil)
			}
			order := map[string]any{"messageId": "order-1"}

			subscribe(t, s, nil, "billing")
			publish(t, s, order, "billing")
			s.Complete(t, s.Take(t, "orders:billing"))
			remove("billing")
			publish(t, s, order, "billing")
			addSubscription(t, s, http.StatusCreated, "audit", nil)
			publish(t, s, order, "billing")
			expectTasks(t, s, "orders:audit", map[string]int{}, "audit came after the message")
			want(t, s, http.StatusNotFound, "", http.MethodGet, "/v1/codeq/tasks/order-1:audit", nil)

			other := map[string]any{"messageId": "order-1", "payload": map[string]any{"another": "message"}}
			if refused := want(t, s, http.StatusConflict, "task_id_conflict", http.MethodPost, suite.PublishPath("orders"), other); refused.Body["messageId"] != "order-1" {
				t.Fatalf("another message with the ID: %s", refused.Raw)
			}

			addSubscription(t, s, http.StatusCreated, fanSearch, nil)
			second := "order-2"
			for n := 3; shards > 1 && shardFor(second+":"+fanSearch, shards) <= shardFor(second+":audit", shards); n++ {
				second = fmt.Sprintf("order-%d", n)
			}
			next := map[string]any{"messageId": second}
			publish(t, s, next, "audit", fanSearch)
			s.Complete(t, s.Take(t, fanSearchQueue))
			remove(fanSearch)
			publish(t, s, next, "audit", fanSearch)
			expectTasks(t, s, "orders:audit", map[string]int{"ready": 1}, "audit has the second message once")

			// The ID of a message is free when its last task is gone.
			want(t, s, http.StatusNoContent, "", http.MethodDelete, suite.PathAdminTask("order-1:billing"), nil) // as its retention does
			publish(t, s, order, "audit")
			expectTasks(t, s, "orders:audit", map[string]int{"ready": 2}, "the first message is a new one for audit")

			// A subscription that is deleted with the tasks that wait for it takes
			// them along, and that frees the ID as well.
			third := map[string]any{"messageId": "refund-1"}
			publish(t, s, third, "audit")
			want(t, s, http.StatusNoContent, "", http.MethodDelete, suite.SubscriptionPath("orders", "audit")+confirmDelete+"&purge=true", nil)
			addSubscription(t, s, http.StatusCreated, fanSearch, nil)
			publish(t, s, third, fanSearch)
			expectTasks(t, s, fanSearchQueue, map[string]int{"ready": 1}, "the third message is a new one for search")
		})
	}
}
