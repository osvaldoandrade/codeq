package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	logsCreatedKey = "createdAt"
	logsTestTopic  = "cf-logs"
	logsTestDLQ    = "cf-logs-dlq"
	logsBatchKey   = "batch"
)

func TestAbsoluteExpiryHTTPRequiresDeadlineAndKeepsOriginalReceipt(t *testing.T) {
	t.Parallel()
	srv := suite.WithDeadlines(t, 0)
	ctx := context.Background()
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 100, "deadLetterTopicRef": logsTestDLQ, "retentionSeconds": 3600, "absoluteExpiry": true}
	status, raw := suite.DoJSON(t, ctx, http.MethodPut, srv.URL()+"/v1/codeq/admin/topics/cf-logs", "dev-token", policy, nil)
	if status != http.StatusCreated {
		t.Fatalf("absolute topic: %d %s", status, raw)
	}
	body := map[string]any{"command": logsTestTopic, "payload": map[string]any{logsBatchKey: "one"}, "taskId": "logs-batch-one", "maxAttempts": 100}
	if status, raw = suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", body, nil); status != http.StatusBadRequest {
		t.Fatalf("missing expiry: %d %s", status, raw)
	}
	body["expiresAt"] = time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339Nano)
	var first map[string]any
	if status, raw = suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", body, &first); status != http.StatusAccepted {
		t.Fatalf("create: %d %s", status, raw)
	}
	if first["expiresAt"] != body["expiresAt"] {
		t.Fatalf("expiry = %v, want %v", first["expiresAt"], body["expiresAt"])
	}
	body["expiresAt"] = time.Now().Add(35 * time.Minute).UTC().Format(time.RFC3339Nano)
	var replay map[string]any
	if status, raw = suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", body, &replay); status != http.StatusAccepted {
		t.Fatalf("replay: %d %s", status, raw)
	}
	if replay["expiresAt"] != first["expiresAt"] || replay[logsCreatedKey] != first[logsCreatedKey] {
		t.Fatalf("replay renewed metadata: first=%v replay=%v", first, replay)
	}
	body["payload"] = map[string]any{logsBatchKey: "changed"}
	if status, raw = suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", body, nil); status != http.StatusConflict {
		t.Fatalf("changed content: %d %s", status, raw)
	}
}

func TestAbsoluteExpiryHTTPRefusesNonDurableActivation(t *testing.T) {
	t.Parallel()
	srv := suite.WithRole(t, "ADMIN")
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 100, "deadLetterTopicRef": logsTestDLQ, "retentionSeconds": 3600, "absoluteExpiry": true}
	if status, raw := suite.DoJSON(t, context.Background(), http.MethodPut, srv.URL()+"/v1/codeq/admin/topics/cf-logs", "dev-token", policy, nil); status != http.StatusUnprocessableEntity || !strings.Contains(raw, "fsyncOnCommit=true") {
		t.Fatalf("non-durable activation=%d %s", status, raw)
	}
}

func TestAbsoluteExpiryHTTPMalformedAndExpiredDeadlines(t *testing.T) {
	t.Parallel()
	srv := suite.WithDeadlines(t, 0)
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 100, "deadLetterTopicRef": logsTestDLQ, "retentionSeconds": 3600, "absoluteExpiry": true}
	if status, raw := suite.DoJSON(t, context.Background(), http.MethodPut, srv.URL()+"/v1/codeq/admin/topics/cf-logs", "dev-token", policy, nil); status != http.StatusCreated {
		t.Fatalf("topic=%d %s", status, raw)
	}
	for _, tc := range []struct {
		value  any
		status int
	}{{"bad", 400}, {123, 400}, {"0001-01-01T00:00:00Z", 400}, {time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), 410}, {time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339Nano), 400}} {
		body := map[string]any{"command": logsTestTopic, "taskId": "logs-invalid", "payload": map[string]int{logsBatchKey: 1}, "expiresAt": tc.value}
		if status, raw := suite.DoJSON(t, context.Background(), http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", body, nil); status != tc.status {
			t.Errorf("expiry=%v status=%d %s want%d", tc.value, status, raw, tc.status)
		}
	}
}

func TestAbsoluteExpiryHTTPBudgetReturnsActionable429AndPreservesLegacy(t *testing.T) {
	t.Parallel()
	srv := suite.WithDeadlines(t, 1)
	ctx := context.Background()
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 100, "deadLetterTopicRef": logsTestDLQ, "retentionSeconds": 3600, "absoluteExpiry": true}
	if status, raw := suite.DoJSON(t, ctx, http.MethodPut, srv.URL()+"/v1/codeq/admin/topics/cf-logs", "dev-token", policy, nil); status != 201 {
		t.Fatalf("topic=%d %s", status, raw)
	}
	body := map[string]any{"command": logsTestTopic, "taskId": "logs-budget-one", "payload": map[string]int{logsBatchKey: 1}, "expiresAt": time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}
	if status, raw := suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", body, nil); status != 202 {
		t.Fatalf("first=%d %s", status, raw)
	}
	if status, raw := suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", body, nil); status != 202 {
		t.Fatalf("replay at capacity=%d %s", status, raw)
	}
	body["taskId"] = "logs-budget-two"
	rawBody, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, srv.URL()+"/v1/codeq/tasks", strings.NewReader(string(rawBody)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer dev-token")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Retry-After") != "30" {
		t.Fatalf("budget status=%d retry=%q", response.StatusCode, response.Header.Get("Retry-After"))
	}
	if status, raw := suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", map[string]any{"command": "ordinary", "payload": map[string]int{"keep": 1}}, nil); status != 202 {
		t.Fatalf("legacy affected=%d %s", status, raw)
	}
}

func TestAbsoluteExpiryRaftThreeNodeFailoverKeepsReceipt(t *testing.T) {
	node.Parallel(t)
	peers := suite.Peers(t)
	nodes := make([]*suite.Voter, 0, 3)
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		nodes = append(nodes, suite.StartRaftNode(t, id, peers, i == 0, true))
	}
	t.Cleanup(func() {
		for _, node := range nodes {
			_ = node.Shutdown()
		}
	})
	leader, _ := suite.WaitForLeader(t, nodes, 20*time.Second)
	ctx := context.Background()
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 100, "deadLetterTopicRef": logsTestDLQ, "retentionSeconds": 3600, "absoluteExpiry": true}
	if status, raw := suite.DoJSON(t, ctx, http.MethodPut, leader.URL()+"/v1/codeq/admin/topics/cf-logs", "dev-token", policy, nil); status != http.StatusCreated {
		t.Fatalf("replicated policy=%d %s", status, raw)
	}
	body := map[string]any{"command": logsTestTopic, "payload": map[string]int{logsBatchKey: 1}, "taskId": "logs-raft-failover", "expiresAt": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339Nano)}
	var first map[string]any
	if status, raw := suite.DoJSON(t, ctx, http.MethodPost, leader.URL()+"/v1/codeq/tasks", "dev-token", body, &first); status != http.StatusAccepted {
		t.Fatalf("replicated create=%d %s", status, raw)
	}
	if err := leader.Shutdown(); err != nil {
		t.Fatal(err)
	}
	survivors := make([]*suite.Voter, 0, 2)
	for _, node := range nodes {
		if node != leader {
			survivors = append(survivors, node)
		}
	}
	next, _ := suite.WaitForLeader(t, survivors, 20*time.Second)
	body["expiresAt"] = time.Now().Add(35 * time.Minute).UTC().Format(time.RFC3339Nano)
	var replay map[string]any
	if status, raw := suite.DoJSON(t, ctx, http.MethodPost, next.URL()+"/v1/codeq/tasks", "dev-token", body, &replay); status != http.StatusAccepted {
		t.Fatalf("post-failover replay=%d %s", status, raw)
	}
	if replay[logsCreatedKey] != first[logsCreatedKey] || replay["expiresAt"] != first["expiresAt"] {
		t.Fatalf("failover renewed accepted receipt: first=%v replay=%v", first, replay)
	}
}

func TestAbsoluteExpiryStrictBindingJWKSHTTPWorkerLifecycle(t *testing.T) {
	t.Parallel()
	s := suite.New(t, true)
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 100, "deadLetterTopicRef": logsTestDLQ, "retentionSeconds": 3600, "absoluteExpiry": true}
	s.Expect(s.Call(http.MethodPut, "/v1/codeq/admin/topics/cf-logs", s.AdminToken("acme"), policy), http.StatusCreated, "", "absolute policy")
	carrier := func(raw map[string]any) { raw["codeq_binding"].(map[string]any)["uid"] = "obs-config-uid" }
	publish := s.BindingToken("Publish", "acme", logsTestTopic, "collector", carrier)
	worker := s.BindingToken("Subscribe", "acme", logsTestTopic, "logs-worker", carrier)
	body := map[string]any{"command": logsTestTopic, "payload": map[string]any{"batchId": "one"}, "taskId": "logs-strict", "maxAttempts": 100, "expiresAt": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339Nano)}
	created := s.Call(http.MethodPost, "/v1/codeq/tasks", publish, body)
	s.Expect(created, http.StatusAccepted, "", "strict Publish")
	claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{logsTestTopic}, "leaseSeconds": 60})
	s.Expect(claimed, http.StatusOK, "", "strict Claim")
	if claimed.Body["id"] != "logs-strict" || claimed.Body[logsCreatedKey] != created.Body[logsCreatedKey] || claimed.Body["expiresAt"] != created.Body["expiresAt"] {
		t.Fatalf("strict Claim lost trusted task metadata: %s", claimed.Raw)
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/logs-strict/heartbeat", worker, map[string]any{"extendSeconds": 60}), http.StatusOK, "", "strict heartbeat")
	read := s.Call(http.MethodGet, "/v1/codeq/tasks/logs-strict", publish, nil)
	s.Expect(read, http.StatusOK, "", "strict read")
	if read.Body["expiresAt"] != created.Body["expiresAt"] {
		t.Fatal("worker lifecycle extended expiry")
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/logs-strict/result", worker, map[string]any{"status": "COMPLETED", "result": map[string]any{"accepted": 1}}), http.StatusOK, "", "strict result")
	// ADR 0012: the acknowledged absolute task is gone at once.
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/logs-strict", publish, nil), http.StatusNotFound, "", "acknowledged read")
}

func TestAbsoluteExpiryHTTPKeepsLargeJSONNumbersSingleAndBatch(t *testing.T) {
	t.Parallel()
	s := suite.New(t, true)
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 100, "deadLetterTopicRef": logsTestDLQ, "retentionSeconds": 3600, "absoluteExpiry": true}
	s.Expect(s.Call(http.MethodPut, "/v1/codeq/admin/topics/cf-logs", s.AdminToken("acme"), policy), http.StatusCreated, "", "absolute policy")
	publish := s.BindingToken("Publish", "acme", logsTestTopic, "precision", nil)
	const payload = `{"large":9007199254740993,"nested":[9223372036854775807,0.1234567890123456789]}`
	for _, batch := range []bool{false, true} {
		id := "logs-precision-single"
		path := "/v1/codeq/tasks"
		if batch {
			id, path = "logs-precision-batch", "/v1/codeq/tasks/batch"
		}
		item := map[string]any{"command": logsTestTopic, "taskId": id, "payload": json.RawMessage(payload), "expiresAt": time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}
		var body any = item
		if batch {
			body = map[string]any{"tasks": []any{item}}
		}
		response := s.Call(http.MethodPost, path, publish, body)
		if batch {
			s.Expect(response, http.StatusOK, "", "batch precision")
			response.Body = response.Body["results"].([]any)[0].(map[string]any)["task"].(map[string]any)
		} else {
			s.Expect(response, http.StatusAccepted, "", "single precision")
		}
		if response.Body["payload"] != payload {
			t.Errorf("batch=%v payload precision lost: %v", batch, response.Body["payload"])
		}
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", publish, map[string]any{"command": logsTestTopic, "payload": nil, "expiresAt": time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}), http.StatusBadRequest, "", "null payload")
}

// TestAWaiterHearsThatATaskWithADeadlineIsGone: such a task leaves nothing
// behind when it ends (ADR 0012), so there is no status to answer with. Whoever
// waits for its result hears then that there is no such task, and not only when
// the time to wait is up.
func TestAWaiterHearsThatATaskWithADeadlineIsGone(t *testing.T) {
	t.Parallel()
	const command, patience = "deadline-awaited", 30 * time.Second
	s := suite.New(t, true)
	s.AbsoluteTopic(command)
	for id, task := range map[string]struct {
		lifetime time.Duration
		end      func(id string) // nil: its time passes
	}{
		"its-time-passes": {lifetime: 5 * time.Second},
		"cancelled":       {lifetime: 30 * time.Minute, end: func(id string) { s.Withdraw(id, "the user closed the export") }},
		"completed": {lifetime: 30 * time.Minute, end: func(id string) {
			deliver(s, command, id, 1, 0)
			done := map[string]any{"status": "COMPLETED", "result": suite.OkResult}
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, done), http.StatusOK, "", "complete")
		}},
	} {
		accountedTask(s, command, map[string]any{"taskId": id, "expiresAt": time.Now().Add(task.lifetime).UTC().Format(time.RFC3339Nano)})
		path, start := "/v1/codeq/tasks/"+id+"/result", time.Now()
		answer := make(chan suite.ApiResult, 1)
		go func() {
			defer close(answer)
			answer <- s.Call(http.MethodGet, fmt.Sprintf("%s?waitSeconds=%d", path, int(patience.Seconds())), suite.StaticProducer, nil)
		}()
		if task.end != nil {
			s.Expect(s.Call(http.MethodGet, path, suite.StaticProducer, nil), http.StatusNotFound, "not_found", id+", before the end")
			task.end(id)
		}
		s.Expect(<-answer, http.StatusNotFound, domain.ErrTaskNotFound.Code, id+", to whoever waits")
		if waited := time.Since(start); waited >= patience {
			t.Errorf("%s: the answer came after %s, when the time to wait was up", id, waited)
		}
	}
}
