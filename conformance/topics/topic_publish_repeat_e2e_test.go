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
				want(s, t, http.StatusNoContent, "", http.MethodDelete, suite.SubscriptionPath("orders", subscription)+confirmDelete, nil)
			}
			order := map[string]any{"messageId": "order-1"}

			subscribe(s, t, nil, "billing")
			publish(s, t, order, "billing")
			s.Complete(t, s.Take(t, "orders:billing"))
			remove("billing")
			publish(s, t, order, "billing")
			addSubscription(s, t, http.StatusCreated, "audit", nil)
			publish(s, t, order, "billing")
			expectTasks(s, t, "orders:audit", map[string]int{}, "audit came after the message")
			want(s, t, http.StatusNotFound, "", http.MethodGet, "/v1/codeq/tasks/order-1:audit", nil)

			other := map[string]any{"messageId": "order-1", "payload": map[string]any{"another": "message"}}
			if refused := want(s, t, http.StatusConflict, "task_id_conflict", http.MethodPost, suite.PublishPath("orders"), other); refused.Body["messageId"] != "order-1" {
				t.Fatalf("another message with the ID: %s", refused.Raw)
			}

			addSubscription(s, t, http.StatusCreated, fanSearch, nil)
			second := "order-2"
			for n := 3; shards > 1 && shardFor(second+":"+fanSearch, shards) <= shardFor(second+":audit", shards); n++ {
				second = fmt.Sprintf("order-%d", n)
			}
			next := map[string]any{"messageId": second}
			publish(s, t, next, "audit", fanSearch)
			s.Complete(t, s.Take(t, fanSearchQueue))
			remove(fanSearch)
			publish(s, t, next, "audit", fanSearch)
			expectTasks(s, t, "orders:audit", map[string]int{"ready": 1}, "audit has the second message once")

			// The ID of a message is free when its last task is gone.
			want(s, t, http.StatusNoContent, "", http.MethodDelete, suite.PathAdminTask("order-1:billing"), nil) // as its retention does
			publish(s, t, order, "audit")
			expectTasks(s, t, "orders:audit", map[string]int{"ready": 2}, "the first message is a new one for audit")

			// A subscription that is deleted with the tasks that wait for it takes
			// them along, and that frees the ID as well.
			third := map[string]any{"messageId": "refund-1"}
			publish(s, t, third, "audit")
			want(s, t, http.StatusNoContent, "", http.MethodDelete, suite.SubscriptionPath("orders", "audit")+confirmDelete+"&purge=true", nil)
			addSubscription(s, t, http.StatusCreated, fanSearch, nil)
			publish(s, t, third, fanSearch)
			expectTasks(s, t, fanSearchQueue, map[string]int{"ready": 1}, "the third message is a new one for search")
		})
	}
}
