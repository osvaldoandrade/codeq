package dispatch

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func newLimitedSuite(t *testing.T) *suite.Suite {
	t.Helper()
	return suite.With(t, func(cfg *node.Settings) { cfg.Limits = suite.TestLimits })
}

// expectOverLimit holds an answer to invalid_request with a message that names
// the setting.
func expectOverLimit(s *suite.Suite, r suite.ApiResult, setting, label string) {
	s.T.Helper()
	s.Expect(r, http.StatusBadRequest, "invalid_request", label)
	if text, _ := r.Body["message"].(string); !strings.Contains(text, setting) {
		s.T.Fatalf("%s: %s; want a message that names %s", label, r.Raw, setting)
	}
}

// TestBodyLimitE2E: limits.maxBodyBytes holds on the five routes that carry
// payloads and on no other.
func TestBodyLimitE2E(t *testing.T) {
	t.Parallel()
	s := newLimitedSuite(t)
	// Fields that the server ignores: the padding of a heartbeat, and the task
	// ID in a single result, which has it in its path.
	s.Node.Allow("pad", "taskId")
	const command = "limits-body"
	limit := suite.TestLimits.MaxBodyBytes
	create := func(pad string) any { return map[string]any{"command": command, "payload": pad} }
	batch := func(pad string) any { return map[string]any{"tasks": []any{create(pad), create("")}} }
	message := func(pad string) any { return map[string]any{"payload": pad} }
	s.Expect(s.Call(http.MethodPut, suite.TopicPath("orders"), suite.StaticProducer, suite.LimitedPolicy(nil)), http.StatusCreated, "", "topic")
	for i := range 4 {
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, create(strings.Repeat("x", i))), http.StatusAccepted, "", "seed")
	}
	ids := s.ClaimAll(command, 4)
	result := func(id string) func(string) any {
		return func(pad string) any {
			return map[string]any{"taskId": id, "status": "COMPLETED", "result": map[string]any{"pad": pad}}
		}
	}
	results := func(pad string) any {
		return map[string]any{"results": []any{result(ids[1])(pad), result(ids[2])("")}}
	}

	for name, tc := range map[string]struct {
		path, token string
		build       func(string) any
		status      int
	}{
		"create":           {"/v1/codeq/tasks", suite.StaticProducer, create, http.StatusAccepted},
		"batch create":     {"/v1/codeq/tasks/batch", suite.StaticProducer, batch, http.StatusOK},
		"publish":          {suite.PublishPath("orders"), suite.StaticProducer, message, http.StatusAccepted},
		"result":           {"/v1/codeq/tasks/" + ids[0] + "/result", suite.StaticWorker, result(ids[0]), http.StatusOK},
		"batch of results": {"/v1/codeq/tasks/batch/results", suite.StaticWorker, results, http.StatusOK},
	} {
		over := s.Call(http.MethodPost, tc.path, tc.token, suite.Sized(t, limit+1, tc.build))
		s.Expect(over, http.StatusRequestEntityTooLarge, "payload_too_large", name+" over the limit")
		if want := "the request body is over the limit of 4096 bytes"; over.Body["message"] != want {
			t.Errorf("%s: message %v, want %q", name, over.Body["message"], want)
		}
		at := s.Call(http.MethodPost, tc.path, tc.token, suite.Sized(t, limit, tc.build))
		s.Expect(at, tc.status, "", name+" at the limit")
		if strings.Contains(at.Raw, `"error"`) {
			t.Errorf("%s at the limit: %s", name, at.Raw)
		}
	}

	// The other routes have a limit of their own, 1 MiB whatever the setting
	// says: this heartbeat is larger than limits.maxBodyBytes.
	heartbeat := func(pad string) any { return map[string]any{"extendSeconds": 60, "pad": pad} }
	path := "/v1/codeq/tasks/" + ids[3] + "/heartbeat"
	s.Expect(s.Call(http.MethodPost, path, suite.StaticWorker, suite.Sized(t, 2*limit, heartbeat)), http.StatusOK, "", "heartbeat over limits.maxBodyBytes")
	s.Expect(s.Call(http.MethodPost, path, suite.StaticWorker, suite.Sized(t, 1<<20+1, heartbeat)), http.StatusRequestEntityTooLarge, "payload_too_large", "heartbeat over 1 MiB")
}

// TestDelayLeaseAndBatchLimitsE2E: a value at a limit passes and one past it
// is refused with a message that names the setting.
func TestDelayLeaseAndBatchLimitsE2E(t *testing.T) {
	t.Parallel()
	s := newLimitedSuite(t)
	const command = "limits-values"
	task := func(extra map[string]any) map[string]any {
		out := map[string]any{"command": command, "payload": 1}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	tooFar := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, task(map[string]any{"delaySeconds": 3600})), http.StatusAccepted, "", "delaySeconds at the limit")
	expectOverLimit(s, s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, task(map[string]any{"delaySeconds": 3601})), "limits.maxDelaySeconds", "delaySeconds over")
	expectOverLimit(s, s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, task(map[string]any{"runAt": tooFar})), "limits.maxDelaySeconds", "runAt over")
	// This delay overflowed time.Duration, so the task was claimable at once.
	expectOverLimit(s, s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, task(map[string]any{"delaySeconds": suite.OverflowSeconds})), "limits.maxDelaySeconds", "delaySeconds of 317 years")

	mixed := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", suite.StaticProducer, map[string]any{"tasks": []any{task(nil), task(map[string]any{"delaySeconds": 3601}), task(nil)}})
	s.Expect(mixed, http.StatusOK, "", "batch at the item limit with one delay over")
	items, _ := mixed.Body["results"].([]any)
	if second, _ := items[1].(map[string]any); len(items) != 3 || second["error"] != "invalid_request" || second["message"] == nil || strings.Count(mixed.Raw, `"error"`) != 1 {
		t.Fatalf("batch with one delay over the limit: %s", mixed.Raw)
	}
	expectOverLimit(s, s.Call(http.MethodPost, "/v1/codeq/tasks/batch", suite.StaticProducer, map[string]any{"tasks": []any{task(nil), task(nil), task(nil), task(nil)}}), "limits.maxCreateBatch", "batch create over")

	claim := func(path string, body map[string]any) suite.ApiResult {
		body["commands"] = []string{command}
		return s.Call(http.MethodPost, path, suite.StaticWorker, body)
	}
	expectOverLimit(s, claim("/v1/codeq/tasks/claim", map[string]any{"leaseSeconds": 121}), "limits.maxLeaseSeconds", "claim over the lease limit")
	// This lease overflowed too: it had expired when the worker got the task.
	expectOverLimit(s, claim("/v1/codeq/tasks/claim", map[string]any{"leaseSeconds": suite.OverflowSeconds}), "limits.maxLeaseSeconds", "lease of 317 years")
	expectOverLimit(s, claim("/v1/codeq/tasks/claim/batch", map[string]any{"leaseSeconds": suite.OverflowSeconds, "count": 1}), "limits.maxLeaseSeconds", "batch claim with a lease of 317 years")
	expectOverLimit(s, claim("/v1/codeq/tasks/claim/batch", map[string]any{"leaseSeconds": 121, "count": 1}), "limits.maxLeaseSeconds", "batch claim over the lease limit")
	expectOverLimit(s, claim("/v1/codeq/tasks/claim/batch", map[string]any{"count": 3}), "limits.maxClaimBatch", "batch claim over the item limit")
	claimed := claim("/v1/codeq/tasks/claim/batch", map[string]any{"leaseSeconds": 120, "count": 2})
	s.Expect(claimed, http.StatusOK, "", "batch claim at both limits")
	tasks, _ := claimed.Body["tasks"].([]any)
	if len(tasks) != 2 {
		t.Fatalf("batch claim: %s; want both ready tasks, which the refused claims left alone", claimed.Raw)
	}
	id, _ := tasks[0].(map[string]any)["id"].(string)
	expectOverLimit(s, s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", suite.StaticWorker, map[string]any{"extendSeconds": 121}), "limits.maxLeaseSeconds", "heartbeat over the lease limit")
	expectOverLimit(s, s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", suite.StaticWorker, map[string]any{"extendSeconds": suite.OverflowSeconds}), "limits.maxLeaseSeconds", "heartbeat of 317 years")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", suite.StaticWorker, map[string]any{"extendSeconds": 120}), http.StatusOK, "", "heartbeat at the lease limit")

	five := make([]any, 5)
	for i := range five {
		five[i] = map[string]any{"taskId": id, "status": "COMPLETED", "result": suite.OkResult}
	}
	expectOverLimit(s, s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", suite.StaticWorker, map[string]any{"results": five}), "limits.maxResultBatch", "batch of results over")
}

// TestScheduleIntervalLimitE2E: a schedule that fires more often than
// limits.minScheduleIntervalSeconds allows is refused and not stored.
func TestScheduleIntervalLimitE2E(t *testing.T) {
	t.Parallel()
	s := newLimitedSuite(t)
	put := func(name, cron string) suite.ApiResult {
		return s.Call(http.MethodPut, "/v1/codeq/admin/schedules/"+name, suite.StaticProducer, map[string]any{"cron": cron, "command": "limits-schedule"})
	}
	expectOverLimit(s, put("too-often", "@every 59s"), "limits.minScheduleIntervalSeconds", "schedule under the interval")
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/schedules/too-often", suite.StaticProducer, nil), http.StatusNotFound, "not_found", "the refused schedule")
	s.Expect(put("every-minute", "* * * * *"), http.StatusCreated, "", "schedule at the interval")
}

// TestCommandRuleE2E: every route that accepts a command for creation refuses
// a name outside the rule.
func TestCommandRuleE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)

	for _, command := range []string{"reports/daily", "with space", "-leading", "ação", strings.Repeat("a", 201)} {
		r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{"command": command, "payload": 1})
		s.Expect(r, http.StatusBadRequest, "invalid_request", "create under "+command)
		batch := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", suite.StaticProducer, map[string]any{"tasks": []any{map[string]any{"command": command, "payload": 1}}})
		if batch.Status != http.StatusOK || !strings.Contains(batch.Raw, `"error":"invalid_request"`) || strings.Contains(batch.Raw, `"task"`) {
			t.Fatalf("batch create under %q: %d %s", command, batch.Status, batch.Raw)
		}
		if ack := s.StreamCreateTask(suite.StaticProducer, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`)}); ack.Ok || ack.GetRefusal().GetCode() != "invalid_request" {
			t.Fatalf("stream create under %q: %v", command, ack)
		}
		put := s.Call(http.MethodPut, "/v1/codeq/admin/schedules/new-name", suite.StaticProducer, map[string]any{"cron": "@yearly", "command": command})
		s.Expect(put, http.StatusUnprocessableEntity, "validation_failed", "schedule under "+command)
		if put.Body["field"] != "command" {
			t.Fatalf("schedule under %q: %s; want the field command", command, put.Raw)
		}
	}
	// The spaces around the command of a schedule are not part of it.
	s.Node.Allow("command")
	padded := s.Call(http.MethodPut, "/v1/codeq/admin/schedules/padded", suite.StaticProducer, map[string]any{"cron": "@yearly", "command": " reports "})
	s.Expect(padded, http.StatusCreated, "", "schedule under a name with spaces around it")
	if spec, _ := padded.Body["spec"].(map[string]any); spec["command"] != "reports" {
		t.Fatalf("schedule under a name with spaces around it: %s", padded.Raw)
	}
	topic := s.Call(http.MethodPut, "/v1/codeq/admin/topics/Not_A_Topic", suite.StaticProducer, map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1, "deadLetterTopicRef": "dlq"})
	s.Expect(topic, http.StatusUnprocessableEntity, "validation_failed", "topic")
	if topic.Body["field"] != "topicName" {
		t.Fatalf("topic: %s; want the field topicName", topic.Raw)
	}
}

// TestProducerStreamLimitsE2E: a create over a limit is refused on its ack
// and the stream goes on. Only a message too large to receive ends it.
func TestProducerStreamLimitsE2E(t *testing.T) {
	t.Parallel()
	s := newLimitedSuite(t)
	const command = "limits-stream"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := producerv1.NewProducerStreamClient(s.ProducerStreams()).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: suite.StaticProducer}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("hello: %v", err)
	}
	payload := func(size int64) []byte { return []byte(`"` + strings.Repeat("x", int(size)-2) + `"`) }
	single := func(task *producerv1.CreateTask) []*producerv1.CreateAck {
		t.Helper()
		if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: task}}); err != nil {
			t.Fatal(err)
		}
		ev, err := stream.Recv()
		if err != nil {
			t.Fatalf("ack: %v", err)
		}
		return []*producerv1.CreateAck{ev.GetCreateAck()}
	}
	batch := func(n int, size int64) []*producerv1.CreateAck {
		t.Helper()
		tasks := make([]*producerv1.CreateTask, n)
		for i := range tasks {
			tasks[i] = &producerv1.CreateTask{Seq: uint64(100 + i), Command: command, Payload: payload(size)}
		}
		if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_CreateBatch{CreateBatch: &producerv1.CreateTaskBatch{Tasks: tasks}}}); err != nil {
			t.Fatal(err)
		}
		ev, err := stream.Recv()
		if err != nil || len(ev.GetCreateAckBatch().GetAcks()) != n {
			t.Fatalf("batch ack: %v %v; want %d acks", ev, err, n)
		}
		return ev.GetCreateAckBatch().GetAcks()
	}
	limit := suite.TestLimits.MaxBodyBytes
	for _, tc := range []struct {
		name, code, names string
		acks              []*producerv1.CreateAck
	}{
		{"payload over", "payload_too_large", "4096 bytes", single(&producerv1.CreateTask{Command: command, Payload: payload(limit + 1)})},
		{"payload at the limit", "", "", single(&producerv1.CreateTask{Command: command, Payload: payload(limit)})},
		{"delay over", "invalid_request", "limits.maxDelaySeconds", single(&producerv1.CreateTask{Command: command, DelaySeconds: 3601})},
		{"run_at over", "invalid_request", "limits.maxDelaySeconds", single(&producerv1.CreateTask{Command: command, RunAt: timestamppb.New(time.Now().Add(2 * time.Hour))})},
		{"delay at the limit", "", "", single(&producerv1.CreateTask{Command: command, DelaySeconds: 3600})},
		{"batch with too many tasks", "invalid_request", "limits.maxCreateBatch", batch(4, 3)},
		{"batch with too much payload", "payload_too_large", "4096 bytes", batch(2, limit/2+1)},
		{"batch at both limits", "", "", batch(3, limit/3)},
	} {
		for i, ack := range tc.acks {
			if why := ack.GetRefusal(); why.GetCode() != tc.code || ack.GetOk() != (tc.code == "") || !strings.Contains(why.GetMessage(), tc.names) {
				t.Errorf("%s: ack %d is %v; want the code %q naming %q", tc.name, i, ack, tc.code, tc.names)
			}
		}
	}

	tooLarge := &producerv1.CreateTask{Command: command, Payload: payload(1 << 20)}
	if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: tooLarge}}); err != nil {
		t.Fatal(err)
	}
	if ev, err := stream.Recv(); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a message over the size of the listener: %v %v; want RESOURCE_EXHAUSTED", ev, err)
	}
}

// TestWorkerStreamLimitsE2E is the same for claims, heartbeats and results.
func TestWorkerStreamLimitsE2E(t *testing.T) {
	t.Parallel()
	s := newLimitedSuite(t)
	const command = "limits-worker"
	for range 2 {
		s.CreateTask(suite.StaticProducer, command)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := workerv1.NewWorkerStreamClient(s.WorkerStreams()).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: suite.StaticWorker}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("hello: %v", err)
	}
	roundTrip := func(ev *workerv1.WorkerEvent) *workerv1.ServerEvent {
		t.Helper()
		if err := stream.Send(ev); err != nil {
			t.Fatal(err)
		}
		answer, err := stream.Recv()
		if err != nil {
			t.Fatalf("answer: %v", err)
		}
		return answer
	}
	ready := func(count, lease int32) *workerv1.ServerEvent {
		return roundTrip(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, Count: count, LeaseSeconds: lease}}})
	}
	for setting, answer := range map[string]*workerv1.ServerEvent{"limits.maxClaimBatch": ready(3, 60), "limits.maxLeaseSeconds": ready(1, 121)} {
		if why := answer.GetReadyRefused().GetRefusal(); why.GetCode() != "invalid_request" || !strings.Contains(why.GetMessage(), setting) {
			t.Fatalf("a claim over %s: %v", setting, answer)
		}
	}
	claimed := ready(2, 120).GetTaskBatch().GetTasks()
	if len(claimed) != 2 {
		t.Fatalf("claim at both limits: %d tasks, want 2: the refused claims took none", len(claimed))
	}
	first, second := claimed[0].Id, claimed[1].Id

	beat := func(seconds int32) *workerv1.HeartbeatAck {
		return roundTrip(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: first, ExtendSeconds: seconds}}}).GetHeartbeatAck()
	}
	if ack := beat(121); ack.GetOk() || ack.GetRefusal().GetCode() != "invalid_request" || !strings.Contains(ack.GetRefusal().GetMessage(), "limits.maxLeaseSeconds") {
		t.Fatalf("heartbeat over the lease limit: %v", ack)
	}
	if ack := beat(120); !ack.GetOk() {
		t.Fatalf("heartbeat at the lease limit: %v", ack)
	}

	result := func(id string, size int64) *workerv1.Result {
		return &workerv1.Result{TaskId: id, Status: string(domain.StatusFailed), Error: strings.Repeat("e", int(size))}
	}
	submit := func(results ...*workerv1.Result) []*workerv1.ResultAck {
		return roundTrip(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: &workerv1.ResultBatch{Results: results}}}).GetResultAckBatch().GetAcks()
	}
	limit := suite.TestLimits.MaxBodyBytes
	alone := roundTrip(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: result(first, limit+1)}}).GetResultAck()
	small := result(first, 1)
	for name, tc := range map[string]struct {
		acks []*workerv1.ResultAck
		n    int
		code string
	}{
		"result over":                 {[]*workerv1.ResultAck{alone}, 1, "payload_too_large"},
		"batch with too many results": {submit(small, small, small, small, small), 5, "invalid_request"},
		"batch with too much payload": {submit(result(first, limit/2+1), result(second, limit/2+1)), 2, "payload_too_large"},
		"batch at the limit":          {submit(result(first, limit/2), result(second, limit/2)), 2, ""},
	} {
		if len(tc.acks) != tc.n {
			t.Fatalf("%s: %d acks, want %d", name, len(tc.acks), tc.n)
		}
		for i, ack := range tc.acks {
			if ack.GetRefusal().GetCode() != tc.code || ack.GetOk() != (tc.code == "") {
				t.Errorf("%s: ack %d is %v, want the code %q", name, i, ack, tc.code)
			}
		}
	}
}
