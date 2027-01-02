package topics

import (
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	confirmDelete = "?deletionPolicy=Delete"
	codeInUse     = "subscription_in_use"
	keyVersion    = "version"
	keyDLQ        = "dlq"
	keyFilter     = "filter"
)

// want sends one request and fails the test when the answer is another one.
func want(s *suite.Server, t *testing.T, status int, code, method, path string, body map[string]any) suite.ApiResult {
	t.Helper()
	r := s.Call(t, method, path, body)
	if r.Status != status || code != "" && r.Body["error"] != code {
		t.Fatalf("%s %s: %d %s; want %d %s", method, path, r.Status, r.Raw, status, code)
	}
	return r
}

// subscribe creates the topic fanTopic with subscriptions of these names, all
// under the same policy.
func subscribe(s *suite.Server, t *testing.T, policy map[string]any, names ...string) {
	t.Helper()
	want(s, t, http.StatusCreated, "", http.MethodPut, suite.TopicPath("orders"), suite.LimitedPolicy(nil))
	for _, name := range names {
		want(s, t, http.StatusCreated, "", http.MethodPut, suite.SubscriptionPath("orders", name), suite.LimitedPolicy(policy))
	}
}

// expectTasks requires that a queue has exactly these tasks, counted by state.
func expectTasks(s *suite.Server, t *testing.T, command string, tasks map[string]int, when string) {
	t.Helper()
	r := want(s, t, http.StatusOK, "", http.MethodGet, suite.QueuePath(command), nil)
	got := map[string]int{}
	for _, state := range []string{"ready", "delayed", "inProgress", keyDLQ} {
		if n, _ := r.Body[state].(float64); n > 0 {
			got[state] = int(n)
		}
	}
	if !maps.Equal(got, tasks) {
		t.Fatalf("%s: the queue %s has %v, want %v", when, command, got, tasks)
	}
}

func TestSubscriptionRoutes(t *testing.T) {
	t.Parallel()
	const limit = 2
	s := suite.StartAt(t, t.TempDir(), 1, func(cfg *node.Settings) { cfg.Limits.MaxSubscriptionsPerTopic = limit })
	path, list := suite.SubscriptionPath("orders", "billing"), suite.TopicPath("orders")+"/subscriptions"
	filtered := suite.LimitedPolicy(map[string]any{keyFilter: map[string]any{"metadata": map[string]string{"region": "eu"}}})

	want(s, t, http.StatusNotFound, "not_found", http.MethodPut, path, filtered)
	want(s, t, http.StatusNotFound, "not_found", http.MethodGet, list, nil)
	subscribe(s, t, nil)
	if r := want(s, t, http.StatusOK, "", http.MethodGet, list, nil); r.Raw != `{"subscriptions":[]}` {
		t.Fatalf("a topic starts with %s", r.Raw)
	}
	want(s, t, http.StatusNotFound, "not_found", http.MethodGet, path, nil)

	created := want(s, t, http.StatusCreated, "", http.MethodPut, path, filtered)
	if created.Body["command"] != "orders:billing" || created.Body[keyVersion] != 1.0 || fmt.Sprint(created.Body[keyFilter]) != "map[metadata:map[region:eu]]" {
		t.Fatalf("create: %s", created.Raw)
	}
	if again := want(s, t, http.StatusOK, "", http.MethodPut, path, filtered); again.Raw != created.Raw {
		t.Fatalf("the same again: %s, want %s", again.Raw, created.Raw)
	}
	changed := want(s, t, http.StatusOK, "", http.MethodPut, path, suite.LimitedPolicy(map[string]any{"maxAttempts": 7}))
	if changed.Body[keyVersion] != 2.0 || changed.Body[keyFilter] != nil || changed.Body["createdAt"] != created.Body["createdAt"] {
		t.Fatalf("change: %s", changed.Raw)
	}
	if got := want(s, t, http.StatusOK, "", http.MethodGet, path, nil); got.Raw != changed.Raw {
		t.Fatalf("read: %s, want %s", got.Raw, changed.Raw)
	}

	want(s, t, http.StatusUnprocessableEntity, "validation_failed", http.MethodPut, suite.SubscriptionPath("orders", "Billing"), suite.LimitedPolicy(nil))
	want(s, t, http.StatusUnprocessableEntity, "validation_failed", http.MethodPut, path, suite.LimitedPolicy(map[string]any{"absoluteExpiry": true}))
	want(s, t, http.StatusBadRequest, "invalid_request", http.MethodPut, path, suite.LimitedPolicy(map[string]any{keyFilter: "eu"}))

	audit := want(s, t, http.StatusCreated, "", http.MethodPut, suite.SubscriptionPath("orders", "audit"), suite.LimitedPolicy(nil))
	want(s, t, http.StatusTooManyRequests, "quota_exceeded", http.MethodPut, suite.SubscriptionPath("orders", "search"), suite.LimitedPolicy(nil))
	billing := want(s, t, http.StatusOK, "", http.MethodPut, path, suite.LimitedPolicy(nil)) // the limit is about new ones
	if all := want(s, t, http.StatusOK, "", http.MethodGet, list, nil); all.Raw != `{"subscriptions":[`+audit.Raw+`,`+billing.Raw+`]}` {
		t.Fatalf("list: %s", all.Raw)
	}
	page := want(s, t, http.StatusOK, "", http.MethodGet, list+"?limit=1", nil)
	next, _ := page.Body["nextCursor"].(string)
	if page.Raw != `{"subscriptions":[`+audit.Raw+`],"nextCursor":"`+next+`"}` || next == "" {
		t.Fatalf("the first page: %s", page.Raw)
	}
	if page = want(s, t, http.StatusOK, "", http.MethodGet, list+"?limit=1&cursor="+next, nil); page.Raw != `{"subscriptions":[`+billing.Raw+`]}` {
		t.Fatalf("the second page: %s", page.Raw)
	}
	want(s, t, http.StatusBadRequest, "invalid_request", http.MethodGet, list+"?cursor=x", nil)

	want(s, t, http.StatusConflict, "topic_in_use", http.MethodDelete, suite.TopicPath("orders")+confirmDelete, nil)
	want(s, t, http.StatusBadRequest, "invalid_request", http.MethodDelete, path, nil)
	for _, name := range []string{"billing", "billing", "audit"} { // the second time there is nothing to delete
		want(s, t, http.StatusNoContent, "", http.MethodDelete, suite.SubscriptionPath("orders", name)+confirmDelete, nil)
	}
	want(s, t, http.StatusNoContent, "", http.MethodDelete, suite.TopicPath("orders")+confirmDelete, nil)
}

// A subscription goes only with an empty queue. purge=true empties it, and leaves
// the task that a worker holds.
func TestDeleteSubscriptionWithTasks(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			subscribe(s, t, nil, "billing", "audit")
			remove, purge := suite.SubscriptionPath("orders", "billing")+confirmDelete, suite.SubscriptionPath("orders", "billing")+confirmDelete+"&purge=true"
			for state, fields := range map[string]map[string]any{"ready": {}, "delayed": {"delaySeconds": 3600}, keyDLQ: {"maxAttempts": 1}} {
				fields["command"] = "orders:billing"
				id := s.Create(t, fields)
				if state == keyDLQ {
					s.Settle(t, s.Take(t, "orders:billing"), "nack", map[string]any{"delaySeconds": 0})
				}
				expectTasks(s, t, "orders:billing", map[string]int{state: 1}, "one task")
				want(s, t, http.StatusConflict, codeInUse, http.MethodDelete, remove, nil)
				want(s, t, http.StatusConflict, codeInUse, http.MethodDelete, remove+"&purge=false", nil)
				want(s, t, http.StatusNoContent, "", http.MethodDelete, suite.PathAdminTask(id), nil)
			}

			held := s.Fill(t, "orders:billing", 1)[0]
			if got := s.Take(t, "orders:billing"); got != held {
				t.Fatalf("claimed %s, want %s", got, held)
			}
			const waiting = 40
			first := s.Fill(t, "orders:billing", waiting)[0]
			for range waiting {
				s.Create(t, map[string]any{"command": "orders:billing", "delaySeconds": 3600})
			}
			other := s.Fill(t, "orders:audit", 1)[0]
			expectTasks(s, t, "orders:billing", map[string]int{"ready": waiting, "delayed": waiting, "inProgress": 1}, "before the purge")
			want(s, t, http.StatusNoContent, "", http.MethodDelete, purge, nil)

			want(s, t, http.StatusNotFound, "not_found", http.MethodGet, suite.SubscriptionPath("orders", "billing"), nil)
			want(s, t, http.StatusNotFound, "task_not_found", http.MethodGet, "/v1/codeq/tasks/"+first, nil)
			expectTasks(s, t, "orders:billing", map[string]int{"inProgress": 1}, "after the purge")
			s.Complete(t, held)

			// What the queue gets now belongs to no subscription, and a deletion
			// of the subscription does not touch it.
			late := s.Fill(t, "orders:billing", 1)[0]
			want(s, t, http.StatusNoContent, "", http.MethodDelete, purge, nil)
			for _, id := range []string{late, other} {
				want(s, t, http.StatusOK, "", http.MethodGet, "/v1/codeq/tasks/"+id, nil)
			}
		})
	}
}

// The queue of a subscription is a queue. Everything that works on one takes its
// command, as it is or escaped in the path, and the policy of the subscription
// governs it.
func TestQueueOfASubscription(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			subscribe(s, t, map[string]any{"maxAttempts": 1, "maxConsumers": 1}, "billing")
			for _, queue := range []string{suite.QueuePath("orders:billing"), suite.QueuePath("orders%3Abilling")} {
				tasks := s.Fill(t, "orders:billing", 2)

				if r := want(s, t, http.StatusOK, "", http.MethodPost, queue+"/pause", nil); r.Body["command"] != "orders:billing" || r.Body["paused"] != true {
					t.Fatalf("pause: %s", r.Raw)
				}
				if id := s.Take(t, "orders:billing"); id != "" {
					t.Fatalf("the paused queue handed out %s", id)
				}
				want(s, t, http.StatusOK, "", http.MethodPost, queue+"/resume", nil)

				held := s.TakeAll(t, "orders:billing")
				if len(held) != 1 {
					t.Fatalf("%d tasks in progress, and maxConsumers of the subscription is 1", len(held))
				}
				s.ExpectStats(t, "orders:billing", map[string]any{"ready": 1, "inProgress": 1, "maxInFlight": 1})
				s.Settle(t, held[0], "nack", map[string]any{"delaySeconds": 0})
				expectTasks(s, t, "orders:billing", map[string]int{"ready": 1, keyDLQ: 1}, "maxAttempts of the subscription is 1")

				listed := want(s, t, http.StatusOK, "", http.MethodGet, queue+"/tasks?state=dlq", nil)
				if dead, _ := listed.Body["tasks"].([]any); len(dead) != 1 || dead[0].(map[string]any)["id"] != held[0] {
					t.Fatalf("listing: %s", listed.Raw)
				}
				alone := want(s, t, http.StatusOK, "", http.MethodGet, queue, nil)
				if all := want(s, t, http.StatusOK, "", http.MethodGet, "/v1/codeq/admin/queues", nil); alone.Body[keyDLQ] != 1.0 || !reflect.DeepEqual(all.Body["queues"], []any{alone.Body}) {
					t.Fatalf("the queue %s in the list of the queues %s", alone.Raw, all.Raw)
				}
				if r := want(s, t, http.StatusOK, "", http.MethodPost, queue+"/dlq/requeue", nil); r.Raw != `{"requeued":1,"remaining":false}` {
					t.Fatalf("requeue: %s", r.Raw)
				}
				if r := want(s, t, http.StatusOK, "", http.MethodPost, queue+"/purge?state=ready", nil); r.Raw != `{"purged":2,"remaining":false}` {
					t.Fatalf("purge: %s", r.Raw)
				}
				for _, id := range tasks {
					want(s, t, http.StatusNotFound, "task_not_found", http.MethodGet, "/v1/codeq/tasks/"+id, nil)
				}
			}
		})
	}
}

// Every node answers with a subscription that was written through a follower, and
// the next leader works under it.
func TestSubscriptionsThroughAFollower(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed()
	leader := c.WaitLeaderOfAll(suite.WakeupTimeout)
	path, policy := suite.SubscriptionPath("orders", "billing"), suite.LimitedPolicy(map[string]any{"maxAttempts": 1, "maxConsumers": 1})
	call := func(node int, method, path string, body any, status int, code string) suite.FwdResp {
		t.Helper()
		r := c.Call(node, method, path, "dev-token", body, nil)
		c.Expect(r, status, code, method+" "+path)
		return r
	}
	eachShows := func(nodes []int, status int, raw string) {
		t.Helper()
		for _, node := range nodes {
			wait.Until(t, wait.DefaultTimeout, c.Nodes[node].ID+" to show the change", func() bool {
				r := c.Call(node, http.MethodGet, path, "dev-token", nil, nil)
				return r.Status == status && (raw == "" || r.Raw == raw)
			})
		}
	}
	call(c.Others(leader)[0], http.MethodPut, suite.TopicPath("orders"), suite.LimitedPolicy(nil), http.StatusCreated, "")
	stored := call(c.Others(leader)[0], http.MethodPut, path, policy, http.StatusCreated, "")
	eachShows([]int{0, 1, 2}, http.StatusOK, stored.Raw)

	c.Nodes[leader].Close()
	next := c.WaitLeaderOfAll(suite.WakeupTimeout)
	follower := c.Others(next)[0]
	if again := call(follower, http.MethodPut, path, policy, http.StatusOK, ""); again.Raw != stored.Raw {
		t.Fatalf("the new leader has %s, want %s", again.Raw, stored.Raw)
	}
	for range 2 {
		id := c.Create(follower, "dev-token", "orders:billing")
		if task := call(next, http.MethodGet, "/v1/codeq/tasks/"+id, nil, http.StatusOK, ""); task.Body["maxAttempts"] != 1.0 {
			t.Fatalf("a task under the policy of the subscription: %s", task.Raw)
		}
	}
	if first, second := c.Take(follower, "orders:billing"), c.Take(follower, "orders:billing"); first == "" || second != "" {
		t.Fatalf("claimed %q and %q, and maxConsumers of the subscription is 1", first, second)
	}
	call(follower, http.MethodDelete, path+confirmDelete, nil, http.StatusConflict, codeInUse)
	call(follower, http.MethodDelete, path+confirmDelete+"&purge=true", nil, http.StatusNoContent, "")
	eachShows([]int{next, follower}, http.StatusNotFound, "")
}
