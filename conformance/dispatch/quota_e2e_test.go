package dispatch

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// itemCodes returns the code of each item in the answer to a batch create, ""
// for an item that is a task.
func itemCodes(s *suite.Suite, r suite.ApiResult) []string {
	s.T.Helper()
	s.Expect(r, http.StatusOK, "", "batch")
	items, _ := r.Body["results"].([]any)
	codes := make([]string, len(items))
	for i, item := range items {
		fields, _ := item.(map[string]any)
		codes[i], _ = fields["error"].(string)
		if (codes[i] == "") != (fields["task"] != nil) {
			s.T.Fatalf("item %d of %s; want a task or an error", i, r.Raw)
		}
	}
	return codes
}

// streamCreateBatch sends one batch of creates on a producer stream, a task for
// each command, and returns the codes of the acks, "" for a task.
func streamCreateBatch(s *suite.Suite, token string, commands ...string) []string {
	s.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := producerv1.NewProducerStreamClient(s.ProducerStreams()).Stream(ctx)
	if err != nil {
		s.T.Fatalf("producer stream: %v", err)
	}
	batch := &producerv1.CreateTaskBatch{}
	for i, command := range commands {
		batch.Tasks = append(batch.Tasks, &producerv1.CreateTask{Seq: uint64(i), Command: command, Payload: []byte(`1`)})
	}
	_ = stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}})
	_ = stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_CreateBatch{CreateBatch: batch}})
	if _, err := stream.Recv(); err != nil {
		s.T.Fatalf("producer hello: %v", err)
	}
	ev, err := stream.Recv()
	acks := ev.GetCreateAckBatch().GetAcks()
	if err != nil || len(acks) != len(commands) {
		s.T.Fatalf("acks of the batch: %v %v", ev, err)
	}
	codes := make([]string, len(acks))
	for _, ack := range acks {
		codes[ack.GetSeq()] = ack.GetRefusal().GetCode()
	}
	return codes
}

// TestAFullQueueRefusesNewTasksE2E: the quota holds right after a start and for
// every way to create a task. A batch creates what there is room for. The tasks
// that the server has go on, and no other queue is concerned.
func TestAFullQueueRefusesNewTasksE2E(t *testing.T) {
	t.Parallel()
	const command, other, quota, full = "bounded", "bounded-too", 4, "queue_full"
	s := suite.With(t, func(cfg *node.Settings) {
		cfg.Limits.MaxQueuedPerQueue = quota
	})
	task := func(command string) map[string]any { return map[string]any{"command": command, "payload": 1} }
	create := func(body any) suite.ApiResult {
		return s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, body)
	}
	later := task(command)
	later["delaySeconds"] = 3600
	s.Expect(create(task(command)), http.StatusAccepted, "", "create before the restart")
	s.Expect(create(later), http.StatusAccepted, "", "create of a delayed task before the restart")
	s.Reboot()
	s.PutSchedule("by-hand", map[string]any{"cron": "@yearly", "command": command})

	batch := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", suite.StaticProducer, map[string]any{"tasks": []any{task(command), task(command), task(command), task(other)}})
	if got, want := itemCodes(s, batch), []string{"", "", full, ""}; !slices.Equal(got, want) {
		t.Fatalf("a batch of three for the two places after the restart: %q, want %q", got, want)
	}
	delayed := task(command)
	delayed["delaySeconds"] = 60
	for label, refused := range map[string]suite.ApiResult{"create": create(task(command)), "create with a delay": create(delayed), "run of a schedule": s.RunSchedule("by-hand")} {
		s.Expect(refused, http.StatusTooManyRequests, full, label)
	}
	if ack := s.StreamCreateTask(suite.StaticProducer, &producerv1.CreateTask{Seq: 1, Command: command}); ack.GetOk() || ack.GetRefusal().GetCode() != full {
		t.Fatalf("create on the stream: %v, want %s", ack, full)
	}
	if got, want := streamCreateBatch(s, suite.StaticProducer, command, other, command), []string{full, "", full}; !slices.Equal(got, want) {
		t.Fatalf("batch on the stream: %q, want %q", got, want)
	}
	s.CreateTask(s.ProducerToken("tenant-b"), command)

	// A new task gets the place of a claimed one, which goes back all the same.
	claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}})
	s.Expect(claimed, http.StatusOK, "", "claim")
	s.Expect(create(task(command)), http.StatusAccepted, "", "create after the claim")
	id, _ := claimed.Body["id"].(string)
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"delaySeconds": 0}), http.StatusOK, "", "nack")
	if ready, delayed := s.Queued(command); ready+delayed != quota+1 {
		t.Fatalf("%d ready and %d delayed tasks, want %d in all", ready, delayed, quota+1)
	}
	s.Expect(create(task(command)), http.StatusTooManyRequests, full, "create over the quota")

	purge := s.Call(http.MethodPost, "/v1/codeq/admin/queues/"+command+"/purge?state=ready", suite.StaticProducer, nil)
	s.Expect(purge, http.StatusOK, "", "purge")
	s.Expect(create(task(command)), http.StatusAccepted, "", "create after the purge")
}

// TestAScheduleMissesItsSlotsWhileItsQueueIsFullE2E: they are in the history,
// they get no task when there is room again, and the schedule goes on.
func TestAScheduleMissesItsSlotsWhileItsQueueIsFullE2E(t *testing.T) {
	t.Parallel()
	const command, name = "bounded-slots", "every-second"
	s := suite.With(t, func(cfg *node.Settings) { cfg.Limits.MaxQueuedPerQueue = 1 })
	first := s.CreateTask(suite.StaticProducer, command)
	s.PutSchedule(name, map[string]any{"cron": "@every 1s", "command": command})
	var record suite.ScheduleRecord
	wait.Until(t, wait.DefaultTimeout, "two slots to pass", func() bool {
		record = s.GetSchedule(name)
		return len(record.RecentRuns) >= 2
	})
	if got := record.Outcomes(); strings.Count(got, "missed") != len(record.RecentRuns) || record.LastTaskID != "" {
		t.Fatalf("history %q with the task %q, want missed slots only", got, record.LastTaskID)
	}
	claim := func() string {
		r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}})
		s.Expect(r, http.StatusOK, "", "claim")
		id, _ := r.Body["id"].(string)
		return id
	}
	if got := claim(); got != first {
		t.Fatalf("claimed %s, want the task that filled the queue, %s", got, first)
	}
	wait.Until(t, wait.DefaultTimeout, "the schedule to fire", func() bool { return s.GetSchedule(name).LastTaskID != "" })
	if ready, delayed := s.Queued(command); ready != 1 || delayed != 0 {
		t.Fatalf("%d ready and %d delayed tasks, want the one of the first slot with room", ready, delayed)
	}
	claim()
}

// TestCatalogQuotasE2E: a tenant that has its topics and its schedules can still
// change and delete them, and nobody else is concerned.
func TestCatalogQuotasE2E(t *testing.T) {
	t.Parallel()
	const quota = 2
	s := suite.With(t, func(cfg *node.Settings) {
		cfg.Limits.MaxTopicsPerTenant, cfg.Limits.MaxSchedulesPerTenant = quota, quota
	})
	for _, tc := range []struct {
		kind       string
		body, next any
		deletion   string
	}{
		{"topics", suite.TopicBody(1), suite.TopicBody(2), "?deletionPolicy=Delete"},
		{"schedules", map[string]any{"cron": "@daily", "command": "x"}, map[string]any{"cron": "@daily", "command": "x", "paused": true}, ""},
	} {
		admin := s.AdminToken("tenant-a")
		put := func(token, name string, body any) suite.ApiResult {
			return s.Call(http.MethodPut, "/v1/codeq/admin/"+tc.kind+"/"+name, token, body)
		}
		s.Expect(put(admin, "first", tc.body), http.StatusCreated, "", tc.kind)
		s.Expect(put(admin, "second", tc.body), http.StatusCreated, "", tc.kind)
		refused := put(admin, "third", tc.body)
		s.Expect(refused, http.StatusTooManyRequests, domain.ErrQuotaExceeded.Code, "the third of two "+tc.kind)
		s.Expect(put(admin, "second", tc.next), http.StatusOK, "", "a change at the quota of "+tc.kind)
		s.Expect(put(s.AdminToken("tenant-b"), "third", tc.body), http.StatusCreated, "", tc.kind+" of another tenant")
		s.Expect(s.Call(http.MethodDelete, "/v1/codeq/admin/"+tc.kind+"/first"+tc.deletion, admin, nil), http.StatusNoContent, "", "delete one of the "+tc.kind)
		s.Expect(put(admin, "third", tc.body), http.StatusCreated, "", "the place of the deleted one of the "+tc.kind)
	}
}

// TestTheNextLeaderAppliesTheQuotas: the counts are right on the node that takes
// over, and a client gets the same answer from every node. A full queue makes
// room by itself, so the client is told when to try again. The catalogs do not.
func TestTheNextLeaderAppliesTheQuotas(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: func(t *testing.T) *node.Settings {
		t.Helper()
		cfg := suite.OneToken(t)
		cfg.Limits.MaxQueuedPerQueue, cfg.Limits.MaxSchedulesPerTenant = 3, 1
		return cfg
	}})
	putSchedule := func(node int, name string) suite.FwdResp {
		return c.Call(node, http.MethodPut, "/v1/codeq/admin/schedules/"+name, "dev-token", map[string]any{"cron": "@yearly", "command": "x"}, nil)
	}
	c.WaitFormed()
	old := c.WaitLeaderOfAll(10 * time.Second)
	c.Create(old, "dev-token", "GENERATE_MASTER")
	c.Create(c.Others(old)[0], "dev-token", "GENERATE_MASTER")
	c.Expect(putSchedule(old, "first"), http.StatusCreated, "", "the first schedule")
	c.Nodes[old].Close()

	next := c.WaitLeaderOfAll(20 * time.Second)
	follower := c.Others(next)[0]
	c.Create(follower, "dev-token", "GENERATE_MASTER")
	for _, node := range []int{follower, next} {
		id := c.Nodes[node].ID
		r := c.Call(node, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, nil)
		c.Expect(r, http.StatusTooManyRequests, domain.ErrQueueFull.Code, "a create for the full queue on "+id)
		if got := r.Header.Get("Retry-After"); got != "5" {
			t.Errorf("Retry-After of the full queue on %s is %q, want 5", id, got)
		}
		r = putSchedule(node, "second")
		c.Expect(r, http.StatusTooManyRequests, domain.ErrQuotaExceeded.Code, "a second schedule on "+id)
		if got := r.Header.Get("Retry-After"); got != "" {
			t.Errorf("Retry-After of the second schedule on %s is %q, want none", id, got)
		}
		c.Expect(putSchedule(node, "first"), http.StatusOK, "", "the first schedule again on "+id)
	}
}
