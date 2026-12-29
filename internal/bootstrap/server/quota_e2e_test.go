package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The end-to-end tests of the quotas of the limits group.

// itemCodes returns the code of each item in the answer to a batch create, ""
// for an item that is a task.
func (s *bindingSuite) itemCodes(r apiResult) []string {
	s.t.Helper()
	s.expect(r, http.StatusOK, "", "batch")
	items, _ := r.body[keyResults].([]any)
	codes := make([]string, len(items))
	for i, item := range items {
		fields, _ := item.(map[string]any)
		codes[i], _ = fields["error"].(string)
		if (codes[i] == "") != (fields[keyTask] != nil) {
			s.t.Fatalf("item %d of %s; want a task or an error", i, r.raw)
		}
	}
	return codes
}

// streamCreateBatch sends one batch of creates on a producer stream, a task for
// each command, and returns the codes of the acks, "" for a task.
func (s *bindingSuite) streamCreateBatch(token string, commands ...string) []string {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := producerv1.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatalf("producer stream: %v", err)
	}
	batch := &producerv1.CreateTaskBatch{}
	for i, command := range commands {
		batch.Tasks = append(batch.Tasks, &producerv1.CreateTask{Seq: uint64(i), Command: command, Payload: []byte(`1`)})
	}
	_ = stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}})
	_ = stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_CreateBatch{CreateBatch: batch}})
	if _, err := stream.Recv(); err != nil {
		s.t.Fatalf("producer hello: %v", err)
	}
	ev, err := stream.Recv()
	acks := ev.GetCreateAckBatch().GetAcks()
	if err != nil || len(acks) != len(commands) {
		s.t.Fatalf("acks of the batch: %v %v", ev, err)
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
	const command, other, quota, full = "bounded", "bounded-too", 4, "queue_full"
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.Limits.MaxQueuedPerQueue = quota
		suiteData(t, cfg, func(_ *pebblestore.DB, repo *pebblestore.TaskRepository) {
			for _, visibleAt := range []time.Time{{}, time.Now().Add(time.Hour)} {
				if _, err := repo.Enqueue(context.Background(), command, `1`, 0, "", 5, "", "", "", visibleAt, localTenant); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
	task := func(command string) map[string]any { return map[string]any{keyCommand: command, keyPayload: 1} }
	create := func(body any) apiResult { return s.call(http.MethodPost, pathTasks, staticProducerTok, body) }
	s.putSchedule("by-hand", map[string]any{keyCron: "@yearly", keyCommand: command})

	batch := s.call(http.MethodPost, pathTasksBatch, staticProducerTok, map[string]any{keyTasks: []any{task(command), task(command), task(command), task(other)}})
	if got, want := s.itemCodes(batch), []string{"", "", full, ""}; !slices.Equal(got, want) {
		t.Fatalf("a batch of three for the two places after the restart: %q, want %q", got, want)
	}
	delayed := task(command)
	delayed[fwdDelay] = 60
	for label, refused := range map[string]apiResult{"create": create(task(command)), "create with a delay": create(delayed), "run of a schedule": s.runSchedule("by-hand")} {
		s.expect(refused, http.StatusTooManyRequests, full, label)
	}
	if ack := s.streamCreateTask(staticProducerTok, &producerv1.CreateTask{Seq: 1, Command: command}); ack.GetOk() || ack.GetRefusal().GetCode() != full {
		t.Fatalf("create on the stream: %v, want %s", ack, full)
	}
	if got, want := s.streamCreateBatch(staticProducerTok, command, other, command), []string{full, "", full}; !slices.Equal(got, want) {
		t.Fatalf("batch on the stream: %q, want %q", got, want)
	}
	s.createTask(s.producerToken(isoTenantB), command)

	// A new task gets the place of a claimed one, which goes back all the same.
	claimed := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
	s.expect(claimed, http.StatusOK, "", "claim")
	s.expect(create(task(command)), http.StatusAccepted, "", "create after the claim")
	id, _ := claimed.body[keyID].(string)
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/nack", staticWorkerTok, map[string]any{fwdDelay: 0}), http.StatusOK, "", "nack")
	if ready, delayed := s.queued(command); ready+delayed != quota+1 {
		t.Fatalf("%d ready and %d delayed tasks, want %d in all", ready, delayed, quota+1)
	}
	s.expect(create(task(command)), http.StatusTooManyRequests, full, "create over the quota")

	purge := s.call(http.MethodPost, pathAdminQueues+"/"+command+"/"+purgeAction+"?state=ready", staticProducerTok, nil)
	s.expect(purge, http.StatusOK, "", "purge")
	s.expect(create(task(command)), http.StatusAccepted, "", "create after the purge")
}

// TestAScheduleMissesItsSlotsWhileItsQueueIsFullE2E: they are in the history,
// they get no task when there is room again, and the schedule goes on.
func TestAScheduleMissesItsSlotsWhileItsQueueIsFullE2E(t *testing.T) {
	t.Parallel()
	const command, name = "bounded-slots", "every-second"
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Limits.MaxQueuedPerQueue = 1 })
	first := s.createTask(staticProducerTok, command)
	s.putSchedule(name, map[string]any{keyCron: "@every 1s", keyCommand: command})
	var record scheduleRecord
	wait.Until(t, wait.DefaultTimeout, "two slots to pass", func() bool {
		record = s.getSchedule(name)
		return len(record.RecentRuns) >= 2
	})
	if got := record.outcomes(); strings.Count(got, "missed") != len(record.RecentRuns) || record.LastTaskID != "" {
		t.Fatalf("history %q with the task %q, want missed slots only", got, record.LastTaskID)
	}
	claim := func() string {
		r := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
		s.expect(r, http.StatusOK, "", "claim")
		id, _ := r.body[keyID].(string)
		return id
	}
	if got := claim(); got != first {
		t.Fatalf("claimed %s, want the task that filled the queue, %s", got, first)
	}
	wait.Until(t, wait.DefaultTimeout, "the schedule to fire", func() bool { return s.getSchedule(name).LastTaskID != "" })
	if ready, delayed := s.queued(command); ready != 1 || delayed != 0 {
		t.Fatalf("%d ready and %d delayed tasks, want the one of the first slot with room", ready, delayed)
	}
	claim()
}

// TestCatalogQuotasE2E: a tenant that has its topics and its schedules can still
// change and delete them, and nobody else is concerned.
func TestCatalogQuotasE2E(t *testing.T) {
	const quota = 2
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.Limits.MaxTopicsPerTenant, cfg.Limits.MaxSchedulesPerTenant = quota, quota
	})
	for _, tc := range []struct {
		kind       string
		body, next any
		deletion   string
	}{
		{"topics", topicBody(1), topicBody(2), "?deletionPolicy=Delete"},
		{"schedules", map[string]any{keyCron: "@daily", keyCommand: "x"}, map[string]any{keyCron: "@daily", keyCommand: "x", "paused": true}, ""},
	} {
		admin := s.adminToken(isoTenantA)
		put := func(token, name string, body any) apiResult {
			return s.call(http.MethodPut, pathAdmin+"/"+tc.kind+"/"+name, token, body)
		}
		s.expect(put(admin, "first", tc.body), http.StatusCreated, "", tc.kind)
		s.expect(put(admin, "second", tc.body), http.StatusCreated, "", tc.kind)
		refused := put(admin, "third", tc.body)
		s.expect(refused, http.StatusTooManyRequests, domain.ErrQuotaExceeded.Code, "the third of two "+tc.kind)
		s.expect(put(admin, "second", tc.next), http.StatusOK, "", "a change at the quota of "+tc.kind)
		s.expect(put(s.adminToken(isoTenantB), "third", tc.body), http.StatusCreated, "", tc.kind+" of another tenant")
		s.expect(s.call(http.MethodDelete, pathAdmin+"/"+tc.kind+"/first"+tc.deletion, admin, nil), http.StatusNoContent, "", "delete one of the "+tc.kind)
		s.expect(put(admin, "third", tc.body), http.StatusCreated, "", "the place of the deleted one of the "+tc.kind)
	}
}

// TestTheNextLeaderAppliesTheQuotas: the counts are right on the node that takes
// over, and a client gets the same answer from every node. A full queue makes
// room by itself, so the client is told when to try again. The catalogs do not.
func TestTheNextLeaderAppliesTheQuotas(t *testing.T) {
	parallelCluster(t)
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: func(t *testing.T) *config.Config {
		t.Helper()
		cfg := staticForwardConfig(t)
		cfg.Limits.MaxQueuedPerQueue, cfg.Limits.MaxSchedulesPerTenant = 3, 1
		return cfg
	}})
	putSchedule := func(node int, name string) fwdResp {
		return c.call(node, http.MethodPut, pathSchedules+"/"+name, fwdToken, map[string]any{keyCron: "@yearly", keyCommand: "x"}, nil)
	}
	c.waitClusterVersion(clusterversion.ScheduleCatalog.Since())
	old := c.waitLeaderOfAll(10 * time.Second)
	c.create(old, fwdToken, fwdCommand)
	c.create(c.others(old)[0], fwdToken, fwdCommand)
	c.expect(putSchedule(old, "first"), http.StatusCreated, "", "the first schedule")
	c.nodes[old].stop()

	next := c.waitLeaderOfAll(20 * time.Second)
	follower := c.others(next)[0]
	c.create(follower, fwdToken, fwdCommand)
	for _, node := range []int{follower, next} {
		id := c.nodes[node].id
		r := c.call(node, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, nil)
		c.expect(r, http.StatusTooManyRequests, domain.ErrQueueFull.Code, "a create for the full queue on "+id)
		if got := r.header.Get(fwdRetryAfter); got != "5" {
			t.Errorf("Retry-After of the full queue on %s is %q, want 5", id, got)
		}
		r = putSchedule(node, "second")
		c.expect(r, http.StatusTooManyRequests, domain.ErrQuotaExceeded.Code, "a second schedule on "+id)
		if got := r.header.Get(fwdRetryAfter); got != "" {
			t.Errorf("Retry-After of the second schedule on %s is %q, want none", id, got)
		}
		c.expect(putSchedule(node, "first"), http.StatusOK, "", "the first schedule again on "+id)
	}
}
