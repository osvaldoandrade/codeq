package server

import (
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The subscriptions of a topic (ADR 0025) through the whole server.

const (
	fanTopic      = "orders"
	fanBilling    = "billing"
	fanAudit      = "audit"
	fanQueue      = fanTopic + ":" + fanBilling
	confirmDelete = "?deletionPolicy=Delete"
	codeInUse     = "subscription_in_use"
	keyVersion    = "version"
	keyDLQ        = "dlq"
	keyFilter     = "filter"
)

// want sends one request and fails the test when the answer is another one.
func (s *wakeupServer) want(t *testing.T, status int, code, method, path string, body map[string]any) apiResult {
	t.Helper()
	r := s.call(t, method, path, body)
	if r.status != status || code != "" && r.body[keyError] != code {
		t.Fatalf("%s %s: %d %s; want %d %s", method, path, r.status, r.raw, status, code)
	}
	return r
}

// subscribe creates the topic fanTopic with subscriptions of these names, all
// under the same policy.
func (s *wakeupServer) subscribe(t *testing.T, policy map[string]any, names ...string) {
	t.Helper()
	s.want(t, http.StatusCreated, "", http.MethodPut, topicPath(fanTopic), limitedPolicy(nil))
	for _, name := range names {
		s.want(t, http.StatusCreated, "", http.MethodPut, subscriptionPath(fanTopic, name), limitedPolicy(policy))
	}
}

// expectTasks requires that a queue has exactly these tasks, counted by state.
func (s *wakeupServer) expectTasks(t *testing.T, command string, want map[string]int, when string) {
	t.Helper()
	r := s.want(t, http.StatusOK, "", http.MethodGet, queuePath(command), nil)
	got := map[string]int{}
	for _, state := range []string{keyReady, keyDelayed, keyInProgress, keyDLQ} {
		if n, _ := r.body[state].(float64); n > 0 {
			got[state] = int(n)
		}
	}
	if !maps.Equal(got, want) {
		t.Fatalf("%s: the queue %s has %v, want %v", when, command, got, want)
	}
}

func TestSubscriptionRoutes(t *testing.T) {
	const limit = 2
	s := startWakeupServerAt(t, t.TempDir(), 1, func(cfg *config.Config) { cfg.Limits.MaxSubscriptionsPerTopic = limit })
	path, list := subscriptionPath(fanTopic, fanBilling), topicPath(fanTopic)+"/subscriptions"
	filtered := limitedPolicy(map[string]any{keyFilter: map[string]any{"metadata": map[string]string{"region": "eu"}}})

	s.want(t, http.StatusNotFound, "not_found", http.MethodPut, path, filtered)
	s.want(t, http.StatusNotFound, "not_found", http.MethodGet, list, nil)
	s.subscribe(t, nil)
	if r := s.want(t, http.StatusOK, "", http.MethodGet, list, nil); r.raw != `{"subscriptions":[]}` {
		t.Fatalf("a topic starts with %s", r.raw)
	}
	s.want(t, http.StatusNotFound, "not_found", http.MethodGet, path, nil)

	created := s.want(t, http.StatusCreated, "", http.MethodPut, path, filtered)
	if created.body[keyCommand] != fanQueue || created.body[keyVersion] != 1.0 || fmt.Sprint(created.body[keyFilter]) != "map[metadata:map[region:eu]]" {
		t.Fatalf("create: %s", created.raw)
	}
	if again := s.want(t, http.StatusOK, "", http.MethodPut, path, filtered); again.raw != created.raw {
		t.Fatalf("the same again: %s, want %s", again.raw, created.raw)
	}
	changed := s.want(t, http.StatusOK, "", http.MethodPut, path, limitedPolicy(map[string]any{keyMaxAttempts: 7}))
	if changed.body[keyVersion] != 2.0 || changed.body[keyFilter] != nil || changed.body["createdAt"] != created.body["createdAt"] {
		t.Fatalf("change: %s", changed.raw)
	}
	if got := s.want(t, http.StatusOK, "", http.MethodGet, path, nil); got.raw != changed.raw {
		t.Fatalf("read: %s, want %s", got.raw, changed.raw)
	}

	s.want(t, http.StatusUnprocessableEntity, "validation_failed", http.MethodPut, subscriptionPath(fanTopic, "Billing"), limitedPolicy(nil))
	s.want(t, http.StatusUnprocessableEntity, "validation_failed", http.MethodPut, path, limitedPolicy(map[string]any{"absoluteExpiry": true}))
	s.want(t, http.StatusBadRequest, "invalid_request", http.MethodPut, path, limitedPolicy(map[string]any{keyFilter: "eu"}))

	audit := s.want(t, http.StatusCreated, "", http.MethodPut, subscriptionPath(fanTopic, fanAudit), limitedPolicy(nil))
	s.want(t, http.StatusTooManyRequests, "quota_exceeded", http.MethodPut, subscriptionPath(fanTopic, "search"), limitedPolicy(nil))
	billing := s.want(t, http.StatusOK, "", http.MethodPut, path, limitedPolicy(nil)) // the limit is about new ones
	if all := s.want(t, http.StatusOK, "", http.MethodGet, list, nil); all.raw != `{"subscriptions":[`+audit.raw+`,`+billing.raw+`]}` {
		t.Fatalf("list: %s", all.raw)
	}
	page := s.want(t, http.StatusOK, "", http.MethodGet, list+"?limit=1", nil)
	next, _ := page.body["nextCursor"].(string)
	if page.raw != `{"subscriptions":[`+audit.raw+`],"nextCursor":"`+next+`"}` || next == "" {
		t.Fatalf("the first page: %s", page.raw)
	}
	if page = s.want(t, http.StatusOK, "", http.MethodGet, list+"?limit=1&cursor="+next, nil); page.raw != `{"subscriptions":[`+billing.raw+`]}` {
		t.Fatalf("the second page: %s", page.raw)
	}
	s.want(t, http.StatusBadRequest, "invalid_request", http.MethodGet, list+"?cursor=x", nil)

	s.want(t, http.StatusConflict, "topic_in_use", http.MethodDelete, topicPath(fanTopic)+confirmDelete, nil)
	s.want(t, http.StatusBadRequest, "invalid_request", http.MethodDelete, path, nil)
	for _, name := range []string{fanBilling, fanBilling, fanAudit} { // the second time there is nothing to delete
		s.want(t, http.StatusNoContent, "", http.MethodDelete, subscriptionPath(fanTopic, name)+confirmDelete, nil)
	}
	s.want(t, http.StatusNoContent, "", http.MethodDelete, topicPath(fanTopic)+confirmDelete, nil)
}

// A subscription goes only with an empty queue. purge=true empties it, and leaves
// the task that a worker holds.
func TestDeleteSubscriptionWithTasks(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			s.subscribe(t, nil, fanBilling, fanAudit)
			remove, purge := subscriptionPath(fanTopic, fanBilling)+confirmDelete, subscriptionPath(fanTopic, fanBilling)+confirmDelete+"&purge=true"
			for state, fields := range map[string]map[string]any{keyReady: {}, keyDelayed: {fwdDelay: 3600}, keyDLQ: {keyMaxAttempts: 1}} {
				fields[keyCommand] = fanQueue
				id := s.create(t, fields)
				if state == keyDLQ {
					s.settle(t, s.take(t, fanQueue), "nack", map[string]any{fwdDelay: 0})
				}
				s.expectTasks(t, fanQueue, map[string]int{state: 1}, "one task")
				s.want(t, http.StatusConflict, codeInUse, http.MethodDelete, remove, nil)
				s.want(t, http.StatusConflict, codeInUse, http.MethodDelete, remove+"&purge=false", nil)
				s.want(t, http.StatusNoContent, "", http.MethodDelete, pathAdminTask(id), nil)
			}

			held := s.fill(t, fanQueue, 1)[0]
			if got := s.take(t, fanQueue); got != held {
				t.Fatalf("claimed %s, want %s", got, held)
			}
			const waiting = 40
			first := s.fill(t, fanQueue, waiting)[0]
			for range waiting {
				s.create(t, map[string]any{keyCommand: fanQueue, fwdDelay: 3600})
			}
			other := s.fill(t, fanTopic+":"+fanAudit, 1)[0]
			s.expectTasks(t, fanQueue, map[string]int{keyReady: waiting, keyDelayed: waiting, keyInProgress: 1}, "before the purge")
			s.want(t, http.StatusNoContent, "", http.MethodDelete, purge, nil)

			s.want(t, http.StatusNotFound, "not_found", http.MethodGet, subscriptionPath(fanTopic, fanBilling), nil)
			s.want(t, http.StatusNotFound, "task_not_found", http.MethodGet, pathTasks+"/"+first, nil)
			s.expectTasks(t, fanQueue, map[string]int{keyInProgress: 1}, "after the purge")
			s.complete(t, held)

			// What the queue gets now belongs to no subscription, and a deletion
			// of the subscription does not touch it.
			late := s.fill(t, fanQueue, 1)[0]
			s.want(t, http.StatusNoContent, "", http.MethodDelete, purge, nil)
			for _, id := range []string{late, other} {
				s.want(t, http.StatusOK, "", http.MethodGet, pathTasks+"/"+id, nil)
			}
		})
	}
}

// The queue of a subscription is a queue. Everything that works on one takes its
// command, as it is or escaped in the path, and the policy of the subscription
// governs it.
func TestQueueOfASubscription(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			s.subscribe(t, map[string]any{keyMaxAttempts: 1, keyMaxConsumers: 1}, fanBilling)
			for _, queue := range []string{queuePath(fanQueue), queuePath(fanTopic + "%3A" + fanBilling)} {
				tasks := s.fill(t, fanQueue, 2)

				if r := s.want(t, http.StatusOK, "", http.MethodPost, queue+"/"+pauseAction, nil); r.body[keyCommand] != fanQueue || r.body[keyPaused] != true {
					t.Fatalf("pause: %s", r.raw)
				}
				if id := s.take(t, fanQueue); id != "" {
					t.Fatalf("the paused queue handed out %s", id)
				}
				s.want(t, http.StatusOK, "", http.MethodPost, queue+"/"+endOfPause, nil)

				held := s.takeAll(t, fanQueue)
				if len(held) != 1 {
					t.Fatalf("%d tasks in progress, and maxConsumers of the subscription is 1", len(held))
				}
				s.expectStats(t, fanQueue, map[string]any{keyReady: 1, keyInProgress: 1, keyMaxInFlight: 1})
				s.settle(t, held[0], "nack", map[string]any{fwdDelay: 0})
				s.expectTasks(t, fanQueue, map[string]int{keyReady: 1, keyDLQ: 1}, "maxAttempts of the subscription is 1")

				listed := s.want(t, http.StatusOK, "", http.MethodGet, queue+"/tasks?state=dlq", nil)
				if dead, _ := listed.body[keyTasks].([]any); len(dead) != 1 || dead[0].(map[string]any)[keyID] != held[0] {
					t.Fatalf("listing: %s", listed.raw)
				}
				alone := s.want(t, http.StatusOK, "", http.MethodGet, queue, nil)
				if all := s.want(t, http.StatusOK, "", http.MethodGet, pathAdminQueues, nil); alone.body[keyDLQ] != 1.0 || !reflect.DeepEqual(all.body["queues"], []any{alone.body}) {
					t.Fatalf("the queue %s in the list of the queues %s", alone.raw, all.raw)
				}
				if r := s.want(t, http.StatusOK, "", http.MethodPost, queue+"/dlq/requeue", nil); r.raw != `{"requeued":1,"remaining":false}` {
					t.Fatalf("requeue: %s", r.raw)
				}
				if r := s.want(t, http.StatusOK, "", http.MethodPost, queue+"/"+purgeAction+"?state=ready", nil); r.raw != `{"purged":2,"remaining":false}` {
					t.Fatalf("purge: %s", r.raw)
				}
				for _, id := range tasks {
					s.want(t, http.StatusNotFound, "task_not_found", http.MethodGet, pathTasks+"/"+id, nil)
				}
			}
		})
	}
}

// Every node answers with a subscription that was written through a follower, and
// the next leader works under it.
func TestSubscriptionsThroughAFollower(t *testing.T) {
	parallelCluster(t)
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	c.waitClusterVersion(clusterversion.Build().Max)
	leader := c.waitLeaderOfAll(wakeupTimeout)
	path, policy := subscriptionPath(fanTopic, fanBilling), limitedPolicy(map[string]any{keyMaxAttempts: 1, keyMaxConsumers: 1})
	call := func(node int, method, path string, body any, status int, code string) fwdResp {
		t.Helper()
		r := c.call(node, method, path, fwdToken, body, nil)
		c.expect(r, status, code, method+" "+path)
		return r
	}
	eachShows := func(nodes []int, status int, raw string) {
		t.Helper()
		for _, node := range nodes {
			wait.Until(t, wait.DefaultTimeout, c.nodes[node].id+" to show the change", func() bool {
				r := c.call(node, http.MethodGet, path, fwdToken, nil, nil)
				return r.status == status && (raw == "" || r.raw == raw)
			})
		}
	}
	call(c.others(leader)[0], http.MethodPut, topicPath(fanTopic), limitedPolicy(nil), http.StatusCreated, "")
	stored := call(c.others(leader)[0], http.MethodPut, path, policy, http.StatusCreated, "")
	eachShows([]int{0, 1, 2}, http.StatusOK, stored.raw)

	c.nodes[leader].stop()
	next := c.waitLeaderOfAll(wakeupTimeout)
	follower := c.others(next)[0]
	if again := call(follower, http.MethodPut, path, policy, http.StatusOK, ""); again.raw != stored.raw {
		t.Fatalf("the new leader has %s, want %s", again.raw, stored.raw)
	}
	for range 2 {
		id := c.create(follower, fwdToken, fanQueue)
		if task := call(next, http.MethodGet, pathTasks+"/"+id, nil, http.StatusOK, ""); task.body[keyMaxAttempts] != 1.0 {
			t.Fatalf("a task under the policy of the subscription: %s", task.raw)
		}
	}
	if first, second := c.take(follower, fanQueue), c.take(follower, fanQueue); first == "" || second != "" {
		t.Fatalf("claimed %q and %q, and maxConsumers of the subscription is 1", first, second)
	}
	call(follower, http.MethodDelete, path+confirmDelete, nil, http.StatusConflict, codeInUse)
	call(follower, http.MethodDelete, path+confirmDelete+"&purge=true", nil, http.StatusNoContent, "")
	eachShows([]int{next, follower}, http.StatusNotFound, "")
}

// fanOutRequest is a request for a route of the subscriptions or a publish, and the
// status it succeeds with.
type fanOutRequest struct {
	method, path string
	body         map[string]any
	status       int
}

// fanOutRequests uses each of these routes. Once the topic is there all of them succeed,
// in this order, and also when the whole list is sent again.
var fanOutRequests = []fanOutRequest{
	{http.MethodPut, subscriptionPath(fanTopic, fanBilling), limitedPolicy(nil), http.StatusCreated},
	{http.MethodGet, subscriptionPath(fanTopic, fanBilling), nil, http.StatusOK},
	{http.MethodGet, topicPath(fanTopic) + "/subscriptions", nil, http.StatusOK},
	{http.MethodPost, publishPath(fanTopic), map[string]any{keyPayload: 1}, http.StatusAccepted},
	{http.MethodDelete, subscriptionPath(fanTopic, fanBilling) + confirmDelete + "&purge=true", nil, http.StatusNoContent},
}

// While the cluster is below the version of the feature nothing of it can be
// written or read.
func TestSubscriptionsWaitForTheirClusterVersion(t *testing.T) {
	held := int(clusterversion.Subscriptions.Since()) - 1
	s := startWakeupServerAt(t, t.TempDir(), 1, func(cfg *config.Config) { cfg.Raft.MaxClusterVersion = &held })
	for _, r := range fanOutRequests {
		s.want(t, http.StatusServiceUnavailable, domain.ErrFeatureUnavailable.Code, r.method, r.path, r.body)
	}
}

// While one member runs the previous release no node stores a subscription: as the
// leader that member would work through its queue without its policy. It does not have
// the routes either, so the other nodes refuse a request themselves instead of passing
// its 404 on. Once the last member has the new build, every node takes all of them.
func TestSubscriptionsOpenWithTheLastUpgradedMember(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c, old, upgraded := startBehindAnOldLeader(t)
	send := func(n *versionNode, r fanOutRequest) (int, string) {
		var body any
		if r.body != nil {
			body = r.body
		}
		return doJSON(t, t.Context(), r.method, n.server.URL+r.path, fwdToken, body, nil)
	}
	for _, r := range fanOutRequests {
		if status, body := send(old, r); status != http.StatusNotFound {
			t.Fatalf("the previous release answers %s %s with %d %s; the test proves nothing", r.method, r.path, status, body)
		}
		for _, n := range upgraded {
			if status, body := send(n, r); status != http.StatusServiceUnavailable || !strings.Contains(body, `"error":"`+domain.ErrFeatureUnavailable.Code+`"`) {
				t.Fatalf("%s %s on %s next to the previous release: %d %s, want 503 %s", r.method, r.path, n.id, status, body, domain.ErrFeatureUnavailable.Code)
			}
		}
	}

	c.restart(old, current, nil)
	c.waitVersion(clusterversion.Build().Max)
	c.waitWrites()
	topic := fanOutRequest{http.MethodPut, topicPath(fanTopic), limitedPolicy(nil), http.StatusCreated}
	if status, body := send(old, topic); status != topic.status {
		t.Fatalf("create the topic: %d %s", status, body)
	}
	for _, n := range c.nodes {
		for _, r := range fanOutRequests {
			var status int
			var body string
			wait.Poll(wakeupTimeout, func() bool {
				status, body = send(n, r)
				// A follower reads its own copy, which can be a moment behind.
				return status != http.StatusNotFound || r.method != http.MethodGet
			})
			if status != r.status {
				t.Fatalf("%s %s on %s after the upgrade: %d %s, want %d", r.method, r.path, n.id, status, body, r.status)
			}
		}
	}
}
