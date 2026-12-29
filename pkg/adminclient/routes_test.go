package adminclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// laterCalls are the operations that the document does not have yet, or not with all of
// their parameters, and laterTypes the schemas that it does not have as the types are here.
// They come with other changes, and a test fails when an entry is not needed any more.
var (
	laterCalls = []string{
		"putTopicSubscription", "getTopicSubscription", "listTopicSubscriptions", "deleteTopicSubscription", "whoAmI",
	}
	laterTypes = []string{"TopicSubscription", "SubscriptionFilter", "Identity"}
)

// route is a call of the client and the operation that it is for.
type route struct {
	operation string
	call      func(ctx context.Context, c *Client) (any, error)
	request   string
	// former is a parameter of the request that only the servers of an earlier release
	// need. The document does not have it any more.
	former string
	// answer is that of the server, unless the document has an example of one.
	answer string
	// result is what the call returns, unless it is the answer.
	result string
}

var someTime = time.Date(2026, 12, 25, 10, 0, 0, 500, time.FixedZone("", 3600))

// nothing is what a call returns that has no result.
func nothing(err error) (any, error) { return nil, err }

// routes has every method of the client that sends one request.
var routes = map[string]route{
	"PutTopic": {
		operation: "putTopic",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.PutTopic(ctx, "orders", TopicPolicy{PriorityTiers: []int{0, 5}, MaxAttempts: 3, Retry: &RetryPolicy{Policy: "fixed", BaseSeconds: 1, MaxSeconds: 2}})
		},
		request: `PUT /v1/codeq/admin/topics/orders {"priorityTiers":[0,5],"maxAttempts":3,"retry":{"policy":"fixed","baseSeconds":1,"maxSeconds":2},"deadLetterTopicRef":""}`,
	},
	"GetTopic": {
		operation: "getTopic",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.GetTopic(ctx, "orders") },
		request:   `GET /v1/codeq/admin/topics/orders`,
	},
	"DeleteTopic": {
		operation: "deleteTopic",
		call:      func(ctx context.Context, c *Client) (any, error) { return nothing(c.DeleteTopic(ctx, "orders")) },
		request:   `DELETE /v1/codeq/admin/topics/orders?deletionPolicy=Delete`,
	},
	"ListTopics": {
		operation: "listTopics",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.ListTopics(ctx, TopicQuery{Limit: 5, Cursor: "c+/"})
		},
		request: `GET /v1/codeq/admin/topics?cursor=c%2B%2F&limit=5`,
		answer:  `{"topics":[],"nextCursor":"d"}`,
	},
	"PutSubscription": {
		operation: "putTopicSubscription",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.PutSubscription(ctx, "orders", "billing", SubscriptionSpec{
				TopicPolicy: TopicPolicy{PriorityTiers: []int{0}, MaxAttempts: 3}, Filter: &SubscriptionFilter{Metadata: map[string]string{"region": "eu"}},
			})
		},
		request: `PUT /v1/codeq/admin/topics/orders/subscriptions/billing {"priorityTiers":[0],"maxAttempts":3,"deadLetterTopicRef":"","filter":{"metadata":{"region":"eu"}}}`,
		answer: `{"tenantId":"acme","topicName":"orders","name":"billing","command":"orders:billing",
			"policy":{"priorityTiers":[0],"maxAttempts":3,"deadLetterTopicRef":""},"filter":{"metadata":{"region":"eu"}},
			"version":1,"createdAt":"2026-12-25T12:00:00Z","updatedAt":"2026-12-25T12:00:00Z"}`,
	},
	"GetSubscription": {
		operation: "getTopicSubscription",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.GetSubscription(ctx, "orders", "billing") },
		request:   `GET /v1/codeq/admin/topics/orders/subscriptions/billing`,
		answer: `{"tenantId":"acme","topicName":"orders","name":"billing","command":"orders:billing",
			"policy":{"priorityTiers":[0],"maxAttempts":3,"deadLetterTopicRef":"orders-dlq"},
			"version":2,"createdAt":"2026-12-25T12:00:00Z","updatedAt":"2026-12-25T12:00:01Z"}`,
	},
	"ListSubscriptions": {
		operation: "listTopicSubscriptions",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.ListSubscriptions(ctx, "orders") },
		request:   `GET /v1/codeq/admin/topics/orders/subscriptions`,
		answer: `{"subscriptions":[{"tenantId":"acme","topicName":"orders","name":"billing","command":"orders:billing",
			"policy":{"priorityTiers":[0],"maxAttempts":3,"deadLetterTopicRef":""},"version":1,"createdAt":"2026-12-25T12:00:00Z","updatedAt":"2026-12-25T12:00:00Z"}]}`,
		result: `[{"tenantId":"acme","topicName":"orders","name":"billing","command":"orders:billing",
			"policy":{"priorityTiers":[0],"maxAttempts":3,"deadLetterTopicRef":""},"version":1,"createdAt":"2026-12-25T12:00:00Z","updatedAt":"2026-12-25T12:00:00Z"}]`,
	},
	"DeleteSubscription": {
		operation: "deleteTopicSubscription",
		call: func(ctx context.Context, c *Client) (any, error) {
			return nothing(c.DeleteSubscription(ctx, "orders", "billing"))
		},
		request: `DELETE /v1/codeq/admin/topics/orders/subscriptions/billing?deletionPolicy=Delete`,
	},
	"PurgeSubscription": {
		operation: "deleteTopicSubscription",
		call: func(ctx context.Context, c *Client) (any, error) {
			return nothing(c.PurgeSubscription(ctx, "orders", "billing"))
		},
		request: `DELETE /v1/codeq/admin/topics/orders/subscriptions/billing?deletionPolicy=Delete&purge=true`,
	},
	"PutSchedule": {
		operation: "putSchedule",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.PutSchedule(ctx, "nightly", ScheduleSpec{
				Cron: "0 3 * * *", Command: "SYNC", Payload: json.RawMessage(`{"n": 9007199254740993, "t": "<é>"}`), CatchUp: &CatchUp{Policy: "all", Max: 24}, Overlap: "skip",
			})
		},
		request: `PUT /v1/codeq/admin/schedules/nightly {"cron":"0 3 * * *","command":"SYNC","payload":{"n":9007199254740993,"t":"<é>"},"catchUp":{"policy":"all","max":24},"overlap":"skip"}`,
	},
	"GetSchedule": {
		operation: "getSchedule",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.GetSchedule(ctx, "nightly") },
		request:   `GET /v1/codeq/admin/schedules/nightly`,
	},
	"DeleteSchedule": {
		operation: "deleteSchedule",
		call:      func(ctx context.Context, c *Client) (any, error) { return nothing(c.DeleteSchedule(ctx, "nightly")) },
		request:   `DELETE /v1/codeq/admin/schedules/nightly`,
	},
	"ListSchedules": {
		operation: "listSchedules",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.ListSchedules(ctx, ScheduleQuery{}) },
		request:   `GET /v1/codeq/admin/schedules`,
		answer:    `{"schedules":[]}`,
	},
	"RunSchedule": {
		operation: "runSchedule",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.RunSchedule(ctx, "nightly") },
		request:   `POST /v1/codeq/admin/schedules/nightly/run`,
	},
	"ListQueues": {
		operation: "listQueues",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.ListQueues(ctx, QueueQuery{AllTenants: true, Limit: 2, Cursor: "next"})
		},
		request: `GET /v1/codeq/admin/queues?allTenants=true&cursor=next&format=list&limit=2`,
		former:  "format",
	},
	"QueueStats": {
		operation: "getQueue",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.QueueStats(ctx, "orders:billing") },
		request:   `GET /v1/codeq/admin/queues/orders:billing`,
	},
	"PauseQueue": {
		operation: "pauseQueue",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.PauseQueue(ctx, "GENERATE_MASTER", "the provider is <down>")
		},
		request: `POST /v1/codeq/admin/queues/GENERATE_MASTER/pause {"reason":"the provider is <down>"}`,
		answer:  `{"command":"GENERATE_MASTER","paused":true,"pausedAt":"2026-12-25T10:00:00.4Z","pausedBy":"ops@acme.example","pauseReason":"the provider is <down>"}`,
		result:  `{"paused":true,"pausedAt":"2026-12-25T10:00:00.4Z","pausedBy":"ops@acme.example","pauseReason":"the provider is <down>"}`,
	},
	"ResumeQueue": {
		operation: "resumeQueue",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.ResumeQueue(ctx, "GENERATE_MASTER", "the provider is back")
		},
		request: `POST /v1/codeq/admin/queues/GENERATE_MASTER/resume {"reason":"the provider is back"}`,
		result:  `{"paused":false}`,
	},
	"PurgeQueue": {
		operation: "purgeQueue",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.PurgeQueue(ctx, "GENERATE_MASTER", domain.QueueStateDLQ, 1000)
		},
		request: `POST /v1/codeq/admin/queues/GENERATE_MASTER/purge?limit=1000&state=dlq`,
	},
	"RequeueDeadLetters": {
		operation: "requeueDeadLetters",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.RequeueDeadLetters(ctx, "GENERATE_MASTER", 0)
		},
		request: `POST /v1/codeq/admin/queues/GENERATE_MASTER/dlq/requeue`,
	},
	"ListTasks": {
		operation: "listQueueTasks",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.ListTasks(ctx, "GENERATE_MASTER", TaskQuery{State: domain.QueueStateReady, Metadata: map[string]string{"owner": "a&b", "kind": "x"}})
		},
		request: `GET /v1/codeq/admin/queues/GENERATE_MASTER/tasks?metadata.kind=x&metadata.owner=a%26b&state=ready`,
		answer:  `{"tasks":[],"nextCursor":"n"}`,
	},
	"GetTask": {
		operation: "getTask",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.GetTask(ctx, "ws-1.export-42") },
		request:   `GET /v1/codeq/tasks/ws-1.export-42`,
	},
	"CancelTask": {
		operation: "cancelTask",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.CancelTask(ctx, "ws-1.export-42", "") },
		request:   `POST /v1/codeq/tasks/ws-1.export-42/cancel {}`,
	},
	"RequeueTask": {
		operation: "requeueTask",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.RequeueTask(ctx, "ws-1.export-42") },
		request:   `POST /v1/codeq/admin/tasks/ws-1.export-42/requeue`,
	},
	"DeleteTask": {
		operation: "deleteTask",
		call:      func(ctx context.Context, c *Client) (any, error) { return nothing(c.DeleteTask(ctx, "ws-1.export-42")) },
		request:   `DELETE /v1/codeq/admin/tasks/ws-1.export-42`,
	},
	"CleanupTasks": {
		operation: "cleanupTasks",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.CleanupTasks(ctx, someTime, 5000) },
		request:   `POST /v1/codeq/admin/tasks/cleanup {"before":"2026-12-25T10:00:00.0000005+01:00","limit":5000}`,
		answer:    `{"deleted":12,"before":"2026-12-25T09:00:00Z","limit":5000}`,
		result:    `12`,
	},
	"ListCallbacks": {
		operation: "listCallbacks",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.ListCallbacks(ctx, CallbackQuery{State: "pending"})
		},
		request: `GET /v1/codeq/admin/callbacks?state=pending`,
		answer: `{"callbacks":[{"id":"evt-1-t","type":"task.completed","state":"pending","taskId":"t","command":"GENERATE_MASTER","webhook":"https://app.example.com/r",
			"occurredAt":"2026-12-25T10:00:21.4Z","attempts":74,"lastAttemptAt":"2026-12-26T09:41:07.3Z","lastError":"answered 503","nextAttemptAt":"2026-12-26T10:41:07.3Z"}]}`,
	},
	"RedeliverCallback": {
		operation: "redeliverCallback",
		call:      func(ctx context.Context, c *Client) (any, error) { return nothing(c.RedeliverCallback(ctx, "evt-1-t")) },
		request:   `POST /v1/codeq/admin/callbacks/evt-1-t/redeliver`,
		answer:    `{"id":"evt-1-t","state":"pending"}`,
	},
	"ListAudit": {
		operation: "listAuditRecords",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.ListAudit(ctx, AuditQuery{Since: someTime, Until: someTime.Add(time.Hour), Action: "queue.purge", Actor: "ops", Target: "MAIL", AllTenants: true, Limit: 9, Cursor: "n"})
		},
		request: `GET /v1/codeq/admin/audit?action=queue.purge&actor=ops&allTenants=true&cursor=n&limit=9&since=2026-12-25T09%3A00%3A00.0000005Z&target=MAIL&until=2026-12-25T10%3A00%3A00.0000005Z`,
	},
	"GetCluster": {
		operation: "listMembers",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.GetCluster(ctx) },
		request:   `GET /v1/codeq/admin/cluster/members`,
		answer: `{"clusterId":"5b0d","groups":[{"group":0,"leader":"n-0","members":[
			{"id":"n-0","raftAddr":"n-0:7000","httpAddr":"http://n-0:8080","suffrage":"voter","leader":true,"lastContactMs":0,"appliedIndex":4711},
			{"id":"n-1","raftAddr":"n-1:7000","httpAddr":"","suffrage":"non-voter","leader":false,"problem":"connection refused"}]}],
			"leftover":[{"id":"n-2","raftAddr":"n-2:7000","httpAddr":"http://n-2:8080"}],"recovery":{"restart":"n-0","lost":["n-1"],"stay":["n-0"]},"awaited":["n-1"]}`,
	},
	"AddMember": {
		operation: "addMember",
		call: func(ctx context.Context, c *Client) (any, error) {
			return c.AddMember(ctx, Member{ID: "n-3", RaftAddr: "n-3:7000", HTTPAddr: "http://n-3:8080"})
		},
		request: `POST /v1/codeq/admin/cluster/members?timeoutSeconds=30 {"id":"n-3","raftAddr":"n-3:7000","httpAddr":"http://n-3:8080"}`,
		answer:  `{"id":"n-3","groups":4,"changed":true}`,
	},
	"RemoveMember": {
		operation: "removeMember",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.RemoveMember(ctx, "n-3") },
		request:   `DELETE /v1/codeq/admin/cluster/members/n-3`,
		answer:    `{"id":"n-3","groups":4,"changed":false}`,
	},
	"ForceRemoveMember": {
		operation: "removeMember",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.ForceRemoveMember(ctx, "n-2") },
		request:   `DELETE /v1/codeq/admin/cluster/members/n-2?force=true`,
		answer:    `{"id":"n-2","groups":4,"changed":true,"recovery":{"restart":"n-0","lost":["n-1","n-2"],"stay":["n-0"]}}`,
	},
	"TransferLeadership": {
		operation: "transferLeadership",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.TransferLeadership(ctx, "n-2") },
		request:   `POST /v1/codeq/admin/cluster/transfer {"to":"n-2"}`,
		answer:    `{"id":"n-2","groups":4,"changed":true}`,
	},
	"Backup": {
		operation: "takeBackup",
		call:      func(ctx context.Context, c *Client) (any, error) { return nothing(c.Backup(ctx, io.Discard)) },
		request:   `POST /v1/codeq/admin/cluster/backup`,
		answer:    string(someBackup(nil)),
	},
	"RaftStatus": {
		operation: "getRaftStatus",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.RaftStatus(ctx) },
		request:   `GET /v1/codeq/raft/status`,
		answer: `{"enabled":true,"numGroups":1,"groups":[{"shardIdx":0,"isLeader":false,"standing":"voter","selfId":"n-1","selfAddr":"n-1:7000",
			"leaderId":"n-0","leaderAddr":"n-0:7000","leaderHTTPAddr":"http://n-0:8080","hasLeader":true}]}`,
		result: `{"enabled":true,"groups":[{"shardIdx":0,"isLeader":false,"standing":"voter","selfId":"n-1","selfAddr":"n-1:7000",
			"leaderId":"n-0","leaderAddr":"n-0:7000","leaderHTTPAddr":"http://n-0:8080","hasLeader":true}]}`,
	},
	"Version": {
		operation: "getVersion",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.Version(ctx) },
		request:   `GET /version`,
	},
	"WhoAmI": {
		operation: "whoAmI",
		call:      func(ctx context.Context, c *Client) (any, error) { return c.WhoAmI(ctx) },
		request:   `GET /v1/codeq/whoami`,
		answer:    `{"subject":"ops","tenantId":"acme","scopes":["codeq:admin"],"eventTypes":[],"expiresAt":"2026-12-25T12:00:00Z"}`,
	},
}

// Each method sends the request that the document has for it, and loses nothing of the
// answer.
func TestEveryCall(t *testing.T) {
	document := openapi.API(t)
	for name, r := range routes {
		t.Run(name, func(t *testing.T) {
			expectNow(t, "laterCalls", laterCalls, r.operation, fits(document, r))
			status, answers := examplesOf(document, r.operation)
			if r.answer != "" {
				answers = []string{r.answer}
			}
			if len(answers) == 0 {
				t.Fatalf("the document has no example of an answer to %s: the table needs one", r.operation)
			}
			for _, answer := range answers {
				server := &nodes{replies: []reply{{status: status, body: answer}}}
				synctest.Test(t, func(t *testing.T) {
					c := server.client(t, oneNode)
					got, err := r.call(t.Context(), c)
					if err != nil {
						t.Fatal(err)
					}
					if got != nil {
						sameJSON(t, got, cmp.Or(r.result, answer))
					}
				})
				if requests := server.requests(); len(requests) != 1 || requests[0] != r.request {
					t.Errorf("sent\n%s, want\n%s", strings.Join(requests, "\n"), r.request)
				}
			}
		})
	}
}

// expectNow fails the test when something does not fit the document, unless it is on the
// list of what comes later. It also fails when it is there and fits.
func expectNow(t *testing.T, list string, later []string, name string, err error) {
	t.Helper()
	switch listed := slices.Contains(later, name); {
	case listed && err == nil:
		t.Errorf("%s fits the document now: take it out of %s", name, list)
	case !listed && err != nil:
		t.Errorf("%s: %v", name, err)
	}
}

func operationOf(document *openapi.Document, id string) *openapi.Operation {
	for _, o := range document.Operations {
		if o.ID == id {
			return o
		}
	}
	return nil
}

// fits returns what is wrong when the request of a call, written as nodes note it, is not
// one for its operation.
func fits(document *openapi.Document, r route) error {
	want := operationOf(document, r.operation)
	if want == nil {
		return fmt.Errorf("the document has no operation %s", r.operation)
	}
	method, rest, _ := strings.Cut(r.request, " ")
	target, body, _ := strings.Cut(rest, " ")
	path, encoded, _ := strings.Cut(target, "?")
	if found := document.Find(method, path); found != want {
		return fmt.Errorf("%s %s is not the operation %s", method, path, r.operation)
	}
	query, err := url.ParseQuery(encoded)
	if err != nil {
		return err
	}
	if r.former != "" && !query.Has(r.former) {
		return fmt.Errorf("the request has no %s", r.former)
	}
	query.Del(r.former)
	return want.CheckRequest(query, []byte(body))
}

// examplesOf returns the status and the examples of the good answer that the document has
// for an operation. An answer without a body is an empty text.
func examplesOf(document *openapi.Document, id string) (status int, bodies []string) {
	o := operationOf(document, id)
	if o == nil {
		return http.StatusOK, []string{""}
	}
	status = slices.Min(slices.Collect(maps.Keys(o.Responses)))
	answer := o.Responses[status].Body
	if answer == nil {
		return status, []string{""}
	}
	examples := slices.Collect(maps.Values(answer.Examples))
	for schema := answer.Schema; schema != nil && len(examples) == 0; schema = schema.Ref {
		examples = schema.Examples
	}
	for _, example := range examples {
		encoded, err := json.Marshal(example)
		if err != nil {
			panic(err)
		}
		bodies = append(bodies, string(encoded))
	}
	return status, bodies
}

// sameJSON fails the test when a value is not the one that want has as JSON.
func sameJSON(t *testing.T, value any, want string) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var left, right any
	if err := json.Unmarshal(encoded, &left); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &right); err != nil {
		t.Fatalf("%v: %s", err, want)
	}
	if !reflect.DeepEqual(left, right) {
		t.Errorf("returned\n%s, want\n%s", encoded, want)
	}
}

func TestEveryMethodIsTested(t *testing.T) {
	client := reflect.TypeFor[*Client]()
	for i := range client.NumMethod() {
		name := client.Method(i).Name
		if _, sends := routes[name]; !sends && iterators[name].walk == nil && name != "Close" {
			t.Errorf("%s is in none of the tables", name)
		}
	}
	covered := map[string]bool{}
	for _, r := range routes {
		covered[r.operation] = true
	}
	for _, o := range openapi.API(t).Operations {
		if strings.HasPrefix(o.Path, "/v1/codeq/admin/") && !covered[o.ID] {
			t.Errorf("the client has no method for %s: %s %s", o.ID, o.Method, o.Path)
		}
	}
}

// The types have the fields of the document, and those that are always there.
func TestTypesHaveTheFieldsOfTheDocument(t *testing.T) {
	type raftStatus struct {
		RaftStatus
		// The client leaves this one out: it is the length of the list.
		NumGroups int `json:"numGroups"`
	}
	types := map[string]any{
		"Topic": Topic{}, "Topic.policy": TopicPolicy{}, "Retry": RetryPolicy{}, "TopicPage": TopicPage{},
		"TopicSubscription": Subscription{}, "SubscriptionFilter": SubscriptionFilter{},
		"ScheduleSpec": ScheduleSpec{}, "CatchUp": CatchUp{}, "Schedule": Schedule{}, "ScheduleRun": ScheduleRun{}, "Schedules": SchedulePage{},
		"QueuePage": QueuePage{}, "AuditPage": AuditPage{}, "AuditRecord": AuditRecord{}, "CallbackPage": CallbackPage{}, "Callback": Callback{},
		"Member": Member{}, "Members": Cluster{}, "MembersOfGroup": Shard{}, "MemberOfGroup": ShardMember{}, "ChangedMember": MemberChange{}, "PlannedRecovery": Recovery{}, "ShardLeader": ShardLeader{},
		"RaftStatus": raftStatus{}, "RaftGroup": ShardStatus{}, "Version": ServerVersion{}, "Identity": Identity{},
	}
	document := openapi.API(t)
	for name, value := range types {
		wrong := &failures{TB: t}
		document.CheckTypes(wrong, map[string]any{name: value})
		expectNow(t, "laterTypes", laterTypes, name, errors.Join(wrong.found...))
	}
}

// failures is a test that only notes how it fails.
type failures struct {
	testing.TB
	found []error
}

func (f *failures) Helper() {}

func (f *failures) Errorf(format string, args ...any) {
	f.found = append(f.found, fmt.Errorf(format, args...))
}
