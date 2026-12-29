package server

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The limits suite runs the server with small limits, so that every one of
// them is met exactly and passed by one.
var testLimits = config.LimitsConfig{
	MaxBodyBytes: 4096, MaxDelaySeconds: 3600, MaxLeaseSeconds: 120, MaxCreateBatch: 3, MaxResultBatch: 4, MaxClaimBatch: 2,
	MinScheduleIntervalSeconds: 60,
}

// overflowSeconds is more nanoseconds than an int64 holds.
const overflowSeconds = 10_000_000_000

func newLimitedSuite(t *testing.T) *bindingSuite {
	t.Helper()
	return newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Limits = testLimits })
}

// sized returns the JSON of build(pad), with the pad that makes it exactly
// size bytes long.
func sized(t *testing.T, size int64, build func(pad string) any) json.RawMessage {
	t.Helper()
	empty, err := json.Marshal(build(""))
	if err != nil {
		t.Fatal(err)
	}
	full, err := json.Marshal(build(strings.Repeat("x", int(size)-len(empty))))
	if err != nil || int64(len(full)) != size {
		t.Fatalf("body of %d bytes: got %d, %v", size, len(full), err)
	}
	return full
}

// expectOverLimit holds an answer to invalid_request with a message that names
// the setting.
func (s *bindingSuite) expectOverLimit(r apiResult, setting, label string) {
	s.t.Helper()
	s.expect(r, http.StatusBadRequest, "invalid_request", label)
	if text, _ := r.body["message"].(string); !strings.Contains(text, setting) {
		s.t.Fatalf("%s: %s; want a message that names %s", label, r.raw, setting)
	}
}

// claimAll claims n tasks of command and returns their IDs.
func (s *bindingSuite) claimAll(command string, n int) []string {
	s.t.Helper()
	ids := make([]string, n)
	for i := range ids {
		r := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}, fwdLease: testLimits.MaxLeaseSeconds})
		s.expect(r, http.StatusOK, "", "claim at the lease limit")
		ids[i], _ = r.body[keyID].(string)
	}
	return ids
}

// TestBodyLimitE2E: limits.maxBodyBytes holds on the five routes that carry
// payloads and on no other.
func TestBodyLimitE2E(t *testing.T) {
	s := newLimitedSuite(t)
	// Fields that the server ignores: the padding of a heartbeat, and the task
	// ID in a single result, which has it in its path.
	s.checked.Allow("pad", fwdTaskID)
	const command = "limits-body"
	limit := testLimits.MaxBodyBytes
	create := func(pad string) any { return map[string]any{keyCommand: command, keyPayload: pad} }
	batch := func(pad string) any { return map[string]any{keyTasks: []any{create(pad), create("")}} }
	message := func(pad string) any { return map[string]any{keyPayload: pad} }
	s.expect(s.call(http.MethodPut, topicPath(fanTopic), staticProducerTok, limitedPolicy(nil)), http.StatusCreated, "", "topic")
	for i := range 4 {
		s.expect(s.call(http.MethodPost, pathTasks, staticProducerTok, create(strings.Repeat("x", i))), http.StatusAccepted, "", "seed")
	}
	ids := s.claimAll(command, 4)
	result := func(id string) func(string) any {
		return func(pad string) any {
			return map[string]any{fwdTaskID: id, keyStatus: statusCompleted, keyResult: map[string]any{"pad": pad}}
		}
	}
	results := func(pad string) any {
		return map[string]any{keyResults: []any{result(ids[1])(pad), result(ids[2])("")}}
	}

	for name, tc := range map[string]struct {
		path, token string
		build       func(string) any
		status      int
	}{
		"create":           {pathTasks, staticProducerTok, create, http.StatusAccepted},
		"batch create":     {pathTasksBatch, staticProducerTok, batch, http.StatusOK},
		"publish":          {publishPath(fanTopic), staticProducerTok, message, http.StatusAccepted},
		"result":           {pathTasks + "/" + ids[0] + "/result", staticWorkerTok, result(ids[0]), http.StatusOK},
		"batch of results": {pathTasks + "/batch/results", staticWorkerTok, results, http.StatusOK},
	} {
		over := s.call(http.MethodPost, tc.path, tc.token, sized(t, limit+1, tc.build))
		s.expect(over, http.StatusRequestEntityTooLarge, "payload_too_large", name+" over the limit")
		if want := "the request body is over the limit of 4096 bytes"; over.body["message"] != want {
			t.Errorf("%s: message %v, want %q", name, over.body["message"], want)
		}
		at := s.call(http.MethodPost, tc.path, tc.token, sized(t, limit, tc.build))
		s.expect(at, tc.status, "", name+" at the limit")
		if strings.Contains(at.raw, `"error"`) {
			t.Errorf("%s at the limit: %s", name, at.raw)
		}
	}

	// The other routes have a limit of their own, 1 MiB whatever the setting
	// says: this heartbeat is larger than limits.maxBodyBytes.
	heartbeat := func(pad string) any { return map[string]any{fwdExtend: 60, "pad": pad} }
	path := pathTasks + "/" + ids[3] + "/heartbeat"
	s.expect(s.call(http.MethodPost, path, staticWorkerTok, sized(t, 2*limit, heartbeat)), http.StatusOK, "", "heartbeat over limits.maxBodyBytes")
	s.expect(s.call(http.MethodPost, path, staticWorkerTok, sized(t, maxControlBodyBytes+1, heartbeat)), http.StatusRequestEntityTooLarge, "payload_too_large", "heartbeat over 1 MiB")
}

// TestDelayLeaseAndBatchLimitsE2E: a value at a limit passes and one past it
// is refused with a message that names the setting.
func TestDelayLeaseAndBatchLimitsE2E(t *testing.T) {
	s := newLimitedSuite(t)
	const command = "limits-values"
	task := func(extra map[string]any) map[string]any {
		out := map[string]any{keyCommand: command, keyPayload: 1}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	tooFar := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	s.expect(s.call(http.MethodPost, pathTasks, staticProducerTok, task(map[string]any{fwdDelay: 3600})), http.StatusAccepted, "", "delaySeconds at the limit")
	s.expectOverLimit(s.call(http.MethodPost, pathTasks, staticProducerTok, task(map[string]any{fwdDelay: 3601})), "limits.maxDelaySeconds", "delaySeconds over")
	s.expectOverLimit(s.call(http.MethodPost, pathTasks, staticProducerTok, task(map[string]any{"runAt": tooFar})), "limits.maxDelaySeconds", "runAt over")
	// This delay overflowed time.Duration, so the task was claimable at once.
	s.expectOverLimit(s.call(http.MethodPost, pathTasks, staticProducerTok, task(map[string]any{fwdDelay: overflowSeconds})), "limits.maxDelaySeconds", "delaySeconds of 317 years")

	mixed := s.call(http.MethodPost, pathTasksBatch, staticProducerTok, map[string]any{keyTasks: []any{task(nil), task(map[string]any{fwdDelay: 3601}), task(nil)}})
	s.expect(mixed, http.StatusOK, "", "batch at the item limit with one delay over")
	items, _ := mixed.body[keyResults].([]any)
	if second, _ := items[1].(map[string]any); len(items) != 3 || second["error"] != "invalid_request" || second["message"] == nil || strings.Count(mixed.raw, `"error"`) != 1 {
		t.Fatalf("batch with one delay over the limit: %s", mixed.raw)
	}
	s.expectOverLimit(s.call(http.MethodPost, pathTasksBatch, staticProducerTok, map[string]any{keyTasks: []any{task(nil), task(nil), task(nil), task(nil)}}), "limits.maxCreateBatch", "batch create over")

	claim := func(path string, body map[string]any) apiResult {
		body[keyCommands] = []string{command}
		return s.call(http.MethodPost, path, staticWorkerTok, body)
	}
	s.expectOverLimit(claim(pathClaim, map[string]any{fwdLease: 121}), "limits.maxLeaseSeconds", "claim over the lease limit")
	// This lease overflowed too: it had expired when the worker got the task.
	s.expectOverLimit(claim(pathClaim, map[string]any{fwdLease: overflowSeconds}), "limits.maxLeaseSeconds", "lease of 317 years")
	s.expectOverLimit(claim(pathClaim+"/batch", map[string]any{fwdLease: overflowSeconds, "count": 1}), "limits.maxLeaseSeconds", "batch claim with a lease of 317 years")
	s.expectOverLimit(claim(pathClaim+"/batch", map[string]any{fwdLease: 121, "count": 1}), "limits.maxLeaseSeconds", "batch claim over the lease limit")
	s.expectOverLimit(claim(pathClaim+"/batch", map[string]any{"count": 3}), "limits.maxClaimBatch", "batch claim over the item limit")
	claimed := claim(pathClaim+"/batch", map[string]any{fwdLease: 120, "count": 2})
	s.expect(claimed, http.StatusOK, "", "batch claim at both limits")
	tasks, _ := claimed.body[keyTasks].([]any)
	if len(tasks) != 2 {
		t.Fatalf("batch claim: %s; want both ready tasks, which the refused claims left alone", claimed.raw)
	}
	id, _ := tasks[0].(map[string]any)[keyID].(string)
	s.expectOverLimit(s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", staticWorkerTok, map[string]any{fwdExtend: 121}), "limits.maxLeaseSeconds", "heartbeat over the lease limit")
	s.expectOverLimit(s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", staticWorkerTok, map[string]any{fwdExtend: overflowSeconds}), "limits.maxLeaseSeconds", "heartbeat of 317 years")
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", staticWorkerTok, map[string]any{fwdExtend: 120}), http.StatusOK, "", "heartbeat at the lease limit")

	five := make([]any, 5)
	for i := range five {
		five[i] = map[string]any{fwdTaskID: id, keyStatus: statusCompleted, keyResult: okResult}
	}
	s.expectOverLimit(s.call(http.MethodPost, pathTasks+"/batch/results", staticWorkerTok, map[string]any{keyResults: five}), "limits.maxResultBatch", "batch of results over")
}

// TestScheduleIntervalLimitE2E: a schedule that fires more often than
// limits.minScheduleIntervalSeconds allows is refused and not stored.
func TestScheduleIntervalLimitE2E(t *testing.T) {
	s := newLimitedSuite(t)
	put := func(name, cron string) apiResult {
		return s.call(http.MethodPut, pathAdmin+"/schedules/"+name, staticProducerTok, map[string]any{"cron": cron, keyCommand: "limits-schedule"})
	}
	s.expectOverLimit(put("too-often", "@every 59s"), "limits.minScheduleIntervalSeconds", "schedule under the interval")
	s.expect(s.call(http.MethodGet, pathAdmin+"/schedules/too-often", staticProducerTok, nil), http.StatusNotFound, "not_found", "the refused schedule")
	s.expect(put("every-minute", "* * * * *"), http.StatusCreated, "", "schedule at the interval")
}

// TestCommandRuleE2E: every route that accepts a command for creation refuses
// a name outside the rule. What an older release stored under such a name
// keeps working after the upgrade: a task is still read, claimed and
// completed, and a schedule still fires.
func TestCommandRuleE2E(t *testing.T) {
	const old, oldSchedule = "reports/daily", "reports/hourly"
	var stored string
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		suiteData(t, cfg, func(db *pebblestore.DB, tasks *pebblestore.TaskRepository) {
			task, err := tasks.Enqueue(context.Background(), old, `{"from":"v0.5"}`, 0, "", 3, "", "", "", time.Time{}, "local-tenant")
			if err != nil {
				t.Fatal(err)
			}
			stored = task.ID
			hourly, err := schedule.New("local-tenant", "old-name", schedule.Spec{Cron: "@hourly", Command: "reports"}, schedulesapp.ParseCron, time.Now().Add(-2*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			hourly.Spec.Command = oldSchedule
			if _, _, err := pebblestore.NewScheduleStore(db).Upsert(context.Background(), hourly); err != nil {
				t.Fatal(err)
			}
		})
	})

	for _, command := range []string{old, "with space", "-leading", "ação", strings.Repeat("a", 201)} {
		r := s.call(http.MethodPost, pathTasks, staticProducerTok, map[string]any{keyCommand: command, keyPayload: 1})
		s.expect(r, http.StatusBadRequest, "invalid_request", "create under "+command)
		batch := s.call(http.MethodPost, pathTasksBatch, staticProducerTok, map[string]any{keyTasks: []any{map[string]any{keyCommand: command, keyPayload: 1}}})
		if batch.status != http.StatusOK || !strings.Contains(batch.raw, `"error":"invalid_request"`) || strings.Contains(batch.raw, `"task"`) {
			t.Fatalf("batch create under %q: %d %s", command, batch.status, batch.raw)
		}
		if ack := s.streamCreateTask(staticProducerTok, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`)}); ack.Ok || ack.GetRefusal().GetCode() != "invalid_request" {
			t.Fatalf("stream create under %q: %v", command, ack)
		}
		for _, name := range []string{"new-name", "old-name"} {
			put := s.call(http.MethodPut, pathAdmin+"/schedules/"+name, staticProducerTok, map[string]any{"cron": "@yearly", keyCommand: command})
			s.expect(put, http.StatusUnprocessableEntity, "validation_failed", "schedule "+name+" under "+command)
			if put.body["field"] != keyCommand {
				t.Fatalf("schedule under %q: %s; want the field command", command, put.raw)
			}
		}
	}
	// The spaces around the command of a schedule are not part of it.
	s.checked.Allow(keyCommand)
	padded := s.call(http.MethodPut, pathAdmin+"/schedules/padded", staticProducerTok, map[string]any{"cron": "@yearly", keyCommand: " reports "})
	s.expect(padded, http.StatusCreated, "", "schedule under a name with spaces around it")
	if spec, _ := padded.body["spec"].(map[string]any); spec[keyCommand] != "reports" {
		t.Fatalf("schedule under a name with spaces around it: %s", padded.raw)
	}
	topic := s.call(http.MethodPut, pathAdmin+"/topics/Not_A_Topic", staticProducerTok, map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1, "deadLetterTopicRef": "dlq"})
	s.expect(topic, http.StatusUnprocessableEntity, "validation_failed", "topic")
	if topic.body["field"] != "topicName" {
		t.Fatalf("topic: %s; want the field topicName", topic.raw)
	}

	read := s.call(http.MethodGet, pathTasks+"/"+stored, staticProducerTok, nil)
	s.expect(read, http.StatusOK, "", "read a task stored under an old name")
	claimed := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{old}})
	s.expect(claimed, http.StatusOK, "", "claim a task stored under an old name")
	if claimed.body[keyID] != stored || read.body[keyCommand] != old {
		t.Fatalf("read %s and claimed %s; want the stored task %s", read.raw, claimed.raw, stored)
	}
	s.expect(s.call(http.MethodPost, pathTasks+"/"+stored+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: okResult}), http.StatusOK, "", "complete it")

	// The slot that was due when the server started.
	wait.Until(t, wait.DefaultTimeout, "the schedule stored under an old name to fire", func() bool {
		r := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{oldSchedule}})
		return r.status == http.StatusOK && r.body[keyCommand] == oldSchedule
	})
}

// TestProducerStreamLimitsE2E: a create over a limit is refused on its ack
// and the stream goes on. Only a message too large to receive ends it.
func TestProducerStreamLimitsE2E(t *testing.T) {
	s := newLimitedSuite(t)
	const command = "limits-stream"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := producerv1.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: staticProducerTok}}}); err != nil {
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
	limit := testLimits.MaxBodyBytes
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

	tooLarge := &producerv1.CreateTask{Command: command, Payload: payload(int64(maxStreamMessageBytes(declaredLimits(&config.Config{Limits: testLimits}))))}
	if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: tooLarge}}); err != nil {
		t.Fatal(err)
	}
	if ev, err := stream.Recv(); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a message over the size of the listener: %v %v; want RESOURCE_EXHAUSTED", ev, err)
	}
}

// TestWorkerStreamLimitsE2E is the same for claims, heartbeats and results.
func TestWorkerStreamLimitsE2E(t *testing.T) {
	s := newLimitedSuite(t)
	const command = "limits-worker"
	for range 2 {
		s.createTask(staticProducerTok, command)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := workerv1.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: staticWorkerTok}}}); err != nil {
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
	limit := testLimits.MaxBodyBytes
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

// TestEveryDeclaredLimitReachesTheRules: each setting has a field of the same
// name in the limits that the server checks, with its value. One that
// declaredLimits leaves out would limit nothing, whatever is configured.
func TestEveryDeclaredLimitReachesTheRules(t *testing.T) {
	var set config.LimitsConfig
	settings := reflect.ValueOf(&set).Elem()
	for i := range settings.NumField() {
		field := settings.Field(i)
		if field.Kind() == reflect.Pointer {
			field.Set(reflect.New(field.Type().Elem()))
			field = field.Elem()
		}
		field.SetInt(int64(100 + i))
	}
	declared := reflect.ValueOf(declaredLimits(&config.Config{Limits: set}))
	if declared.NumField() != settings.NumField() {
		t.Errorf("%d settings and %d limits", settings.NumField(), declared.NumField())
	}
	for i := range settings.NumField() {
		name := settings.Type().Field(i).Name
		if got := declared.FieldByName(name); !got.IsValid() || got.Int() != int64(100+i) {
			t.Errorf("%s: %v, want %d", name, got, 100+i)
		}
	}
}

func TestStreamMessageSizeFollowsTheBodyLimit(t *testing.T) {
	for body, want := range map[int64]int{0: 4 << 20, 1 << 20: 4 << 20, 16 << 20: 64 << 20, 4096: 1 << 20} {
		if got := maxStreamMessageBytes(declaredLimits(&config.Config{Limits: config.LimitsConfig{MaxBodyBytes: body}})); got != want {
			t.Errorf("limits.maxBodyBytes %d: messages of %d bytes, want %d", body, got, want)
		}
	}
}

// The configuration refuses, in Raft mode, a body limit that a follower could
// not forward.
func TestRaftBodyLimitIsWhatAFollowerForwards(t *testing.T) {
	if config.MaxRaftBodyBytes != leaderforward.MaxBodyBytes {
		t.Fatalf("config.MaxRaftBodyBytes = %d, a follower forwards %d", config.MaxRaftBodyBytes, leaderforward.MaxBodyBytes)
	}
}
