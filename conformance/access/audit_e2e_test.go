package access

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// auditSecret is in every payload, result, webhook and key of the tasks, and
// in the reason of each worker that failed one.
const auditSecret = "kept-out-of-the-trail"

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// auditStep is one request of an administrator. record is what it leaves in
// the trail, besides who sent it and when. Without an action it leaves none.
type auditStep struct {
	route, path string
	body        any
	status      int
	record      adminclient.AuditRecord
}

// auditWorld is a server with tasks of tenant A in every state that an
// administrator can act on.
type auditWorld struct {
	*suite.Suite
	producer, worker, admin string
	// webhook is a receiver on this machine that refuses every callback. Its URL
	// has the secret twice.
	webhook string
	// dead are three dead letters of the command DEAD. waiting is a ready task,
	// held one that a worker has, and done one that has a result.
	dead                []string
	waiting, held, done string
	// unheard is the callback of done, which was given up.
	unheard string
	// withdrawn is a ready task that an administrator cancels.
	withdrawn string
}

func newAuditWorld(t *testing.T) *auditWorld {
	t.Helper()
	receiver := suite.NewEventReceiver(t, http.StatusServiceUnavailable)
	w := &auditWorld{Suite: suite.With(t, func(cfg *node.Settings) { cfg.ResultWebhookMaxAttempts = 1 })}
	w.webhook = strings.Replace(receiver.Url, "://", "://svc:"+auditSecret+"@", 1) + "/notify?key=" + auditSecret
	w.producer, w.worker, w.admin = w.ProducerToken("tenant-a"), w.WorkerToken("tenant-a", "worker"), w.AdminToken("tenant-a")
	return w
}

// create makes a task that holds the secret in everything that a producer can
// write into it: its payload, its metadata, its webhook and its keys.
func (w *auditWorld) create(command string, maxAttempts int) string {
	w.T.Helper()
	r := w.Call(http.MethodPost, "/v1/codeq/tasks", w.producer, map[string]any{
		"command": command, "maxAttempts": maxAttempts, "payload": map[string]any{"secret": auditSecret},
		"metadata": map[string]string{"note": auditSecret}, "webhook": w.webhook, "concurrencyKey": auditSecret,
		"idempotencyKey": auditSecret + "-" + command + "-" + strconv.Itoa(len(w.dead)),
	})
	w.Expect(r, http.StatusAccepted, "", "create "+command)
	id, _ := r.Body["id"].(string)
	return id
}

func (w *auditWorld) claim(command, id string) {
	w.T.Helper()
	r := w.Call(http.MethodPost, "/v1/codeq/tasks/claim", w.worker, map[string]any{"commands": []string{command}, "leaseSeconds": 600})
	w.Expect(r, http.StatusOK, "", "claim "+command)
	if r.Body["id"] != id {
		w.T.Fatalf("claimed %v, want %s", r.Body["id"], id)
	}
}

// old finishes one task in a topic that keeps it for a second, waits until its retention
// is over, and returns the time from which a cleanup takes it. Nothing else goes so soon.
func (w *auditWorld) old() (cutoff string) {
	w.T.Helper()
	w.Expect(w.Call(http.MethodPut, suite.TopicPath("old"), w.admin, map[string]any{"priorityTiers": []int{0}, "maxAttempts": 3, "retentionSeconds": 1}), http.StatusCreated, "", "a topic with a short retention")
	id := w.create("old", 3)
	w.claim("old", id)
	w.Expect(w.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", w.worker, map[string]any{"status": "COMPLETED", "result": suite.OkResult}), http.StatusOK, "", "finish")
	w.GivenUp(w.admin, id)
	after := time.Now().Add(3 * time.Second).Truncate(time.Second)
	wait.Until(w.T, wait.DefaultTimeout, "the end of a retention", func() bool { return time.Now().After(after) })
	return after.UTC().Format(time.RFC3339)
}

func (w *auditWorld) fill() {
	w.T.Helper()
	for range 3 {
		id := w.create("DEAD", 1)
		w.claim("DEAD", id)
		w.Expect(w.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", w.worker, map[string]any{"reason": auditSecret}), http.StatusOK, "", "nack")
		w.dead = append(w.dead, id)
	}
	w.waiting, w.withdrawn = w.create("WAITING", 3), w.create("WITHDRAWN", 3)
	w.held = w.create("HELD", 3)
	w.claim("HELD", w.held)
	w.done = w.create("DONE", 3)
	w.claim("DONE", w.done)
	result := map[string]any{"status": "COMPLETED", "result": map[string]any{"secret": auditSecret}}
	w.Expect(w.Call(http.MethodPost, "/v1/codeq/tasks/"+w.done+"/result", w.worker, result), http.StatusOK, "", "finish")
	w.unheard = w.GivenUp(w.admin, w.done)
}

// Routes of the administrative writes.
const (
	putTopicRoute           = "PUT /v1/codeq/admin/topics/:topicName"
	deleteTopicRoute        = "DELETE /v1/codeq/admin/topics/:topicName"
	putSubscriptionRoute    = "PUT /v1/codeq/admin/topics/:topicName/subscriptions/:name"
	deleteSubscriptionRoute = "DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name"
	putScheduleRoute        = "PUT /v1/codeq/admin/schedules/:name"
	deleteScheduleRoute     = "DELETE /v1/codeq/admin/schedules/:name"
	runScheduleRoute        = "POST /v1/codeq/admin/schedules/:name/run"
	requeueTaskRoute        = "POST /v1/codeq/admin/tasks/:id/requeue"
	deleteTaskRoute         = "DELETE /v1/codeq/admin/tasks/:id"
	pauseQueueRoute         = "POST /v1/codeq/admin/queues/:command/pause"
	resumeQueueRoute        = "POST /v1/codeq/admin/queues/:command/resume"
	purgeQueueRoute         = "POST /v1/codeq/admin/queues/:command/purge"
	requeueDLQRoute         = "POST /v1/codeq/admin/queues/:command/dlq/requeue"
	cleanupRoute            = "POST /v1/codeq/admin/tasks/cleanup"
	cancelTaskRoute         = "POST /v1/codeq/tasks/:id/cancel"
	redeliverRoute          = "POST /v1/codeq/admin/callbacks/:id/redeliver"
	// No administrative one: a publish leaves no record, whoever sends it.
	publishRoute = "POST /v1/codeq/topics/:topicName/publish"
)

// clusterWrites are the ones about the cluster. An administrator of a tenant
// cannot use them. What they leave is in TestABackupIsOnRecordBeforeItIsSent,
// TestANodeJoinsUnderLoadLeadsAndLeaves and TestARemovalLeavesAQuorum.
var clusterWrites = map[string]string{
	"POST /v1/codeq/admin/cluster/backup": "/v1/codeq/admin/cluster/backup",
	addsMember:                            "/v1/codeq/admin/cluster/members",
	removesMember:                         "/v1/codeq/admin/cluster/members/node-4",
	movesLead:                             "/v1/codeq/admin/cluster/transfer",
	keepsRecord:                           "/v1/codeq/admin/cluster/node/transferred",
}

// steps uses every administrative write in every way that ends differently for
// the trail.
func (w *auditWorld) steps(cutoff string) []auditStep {
	const removal = "?deletionPolicy=Delete"
	topic, schedule := "/v1/codeq/admin/topics/", "/v1/codeq/admin/schedules/"
	nightly := func(paused bool) map[string]any {
		return map[string]any{
			"cron": "0 0 29 2 *", "command": "NIGHTLY", "paused": paused, "payload": map[string]any{"secret": auditSecret},
			"webhook": w.webhook,
		}
	}
	never := nightly(false)
	never["cron"] = "never"
	const unheardOf = "evt-0123456789abcdef-no-such-task"
	forDead, queue := map[string]any{"command": "DEAD"}, "/v1/codeq/admin/queues/DEAD/"
	purge := queue + "purge?state=ready"
	purged := func(n int, remaining bool) adminclient.AuditRecord {
		return adminclient.AuditRecord{Action: "queue.purge", Target: "DEAD", Detail: map[string]any{"state": "ready", "purged": n, "remaining": remaining}}
	}
	refusal := func(action string, target, code string, detail map[string]any) adminclient.AuditRecord {
		return adminclient.AuditRecord{Action: action, Target: target, Outcome: "refused", Code: code, Detail: detail}
	}
	ledger := topic + "billing/subscriptions/ledger"
	message := map[string]any{"payload": map[string]any{"secret": auditSecret}, "metadata": map[string]string{"note": auditSecret}, "webhook": w.webhook}
	return []auditStep{
		{cleanupRoute, "/v1/codeq/admin/tasks/cleanup", map[string]any{"before": cutoff}, http.StatusOK, adminclient.AuditRecord{Action: "task.cleanup", Detail: map[string]any{"before": cutoff, "deleted": 1}}},
		{cleanupRoute, "/v1/codeq/admin/tasks/cleanup", nil, http.StatusOK, adminclient.AuditRecord{}},
		{cleanupRoute, "/v1/codeq/admin/tasks/cleanup", map[string]any{"before": "2999-01-01T00:00:00Z"}, http.StatusBadRequest, adminclient.AuditRecord{}},

		{putTopicRoute, topic + "billing", suite.TopicBody(20), http.StatusCreated, adminclient.AuditRecord{Action: "topic.upsert", Target: "billing", VersionAfter: 1}},
		{putTopicRoute, topic + "billing", suite.TopicBody(20), http.StatusOK, adminclient.AuditRecord{}},
		{putTopicRoute, topic + "billing", suite.TopicBody(30), http.StatusOK, adminclient.AuditRecord{Action: "topic.upsert", Target: "billing", VersionBefore: 1, VersionAfter: 2}},
		{putTopicRoute, topic + "Not_A_Topic", suite.TopicBody(20), http.StatusUnprocessableEntity, refusal("topic.upsert", "Not_A_Topic", "validation_failed", nil)},
		{putTopicRoute, topic + "billing", json.RawMessage(`[1]`), http.StatusBadRequest, adminclient.AuditRecord{}},

		{putSubscriptionRoute, ledger, suite.TopicBody(20), http.StatusCreated, adminclient.AuditRecord{Action: "subscription.upsert", Target: "billing:ledger", VersionAfter: 1}},
		{putSubscriptionRoute, ledger, suite.TopicBody(20), http.StatusOK, adminclient.AuditRecord{}},
		{putSubscriptionRoute, ledger, suite.TopicBody(30), http.StatusOK, adminclient.AuditRecord{Action: "subscription.upsert", Target: "billing:ledger", VersionBefore: 1, VersionAfter: 2}},
		{putSubscriptionRoute, topic + "billing/subscriptions/Not_A_Name", suite.TopicBody(20), http.StatusUnprocessableEntity, refusal("subscription.upsert", "billing:Not_A_Name", "validation_failed", nil)},
		{putSubscriptionRoute, topic + "shipping/subscriptions/ledger", suite.TopicBody(20), http.StatusNotFound, refusal("subscription.upsert", "shipping:ledger", "not_found", nil)},
		{putSubscriptionRoute, ledger, json.RawMessage(`[1]`), http.StatusBadRequest, adminclient.AuditRecord{}},
		{deleteTopicRoute, topic + "billing" + removal, nil, http.StatusConflict, refusal("topic.delete", "billing", "topic_in_use", nil)},
		{publishRoute, suite.PublishPath("billing"), message, http.StatusAccepted, adminclient.AuditRecord{}},
		{deleteSubscriptionRoute, ledger + removal, nil, http.StatusConflict, refusal("subscription.delete", "billing:ledger", "subscription_in_use", map[string]any{"purged": 0})},
		{deleteSubscriptionRoute, ledger + removal + "&purge=true", nil, http.StatusNoContent, adminclient.AuditRecord{Action: "subscription.delete", Target: "billing:ledger", VersionBefore: 2, Detail: map[string]any{"purged": 1}}},
		{deleteSubscriptionRoute, ledger + removal + "&purge=true", nil, http.StatusNoContent, adminclient.AuditRecord{}},
		{deleteSubscriptionRoute, ledger, nil, http.StatusBadRequest, adminclient.AuditRecord{}},

		{deleteTopicRoute, topic + "billing" + removal, nil, http.StatusNoContent, adminclient.AuditRecord{Action: "topic.delete", Target: "billing", VersionBefore: 2}},
		{deleteTopicRoute, topic + "billing" + removal, nil, http.StatusNoContent, adminclient.AuditRecord{}},

		{putScheduleRoute, schedule + "nightly", nightly(false), http.StatusCreated, adminclient.AuditRecord{Action: "schedule.upsert", Target: "nightly", VersionAfter: 1, Detail: map[string]any{"command": "NIGHTLY", "paused": false}}},
		{putScheduleRoute, schedule + "nightly", nightly(true), http.StatusOK, adminclient.AuditRecord{Action: "schedule.upsert", Target: "nightly", VersionBefore: 1, VersionAfter: 2, Detail: map[string]any{"command": "NIGHTLY", "paused": true}}},
		{putScheduleRoute, schedule + "nightly", never, http.StatusUnprocessableEntity, refusal("schedule.upsert", "nightly", "validation_failed", nil)},
		// The answer names the task.
		{runScheduleRoute, schedule + "nightly/run", nil, http.StatusAccepted, adminclient.AuditRecord{Action: "schedule.run", Target: "nightly", Detail: map[string]any{"command": "NIGHTLY", "taskId": ""}}},
		{runScheduleRoute, schedule + "weekly/run", nil, http.StatusNotFound, refusal("schedule.run", "weekly", "not_found", nil)},
		{deleteScheduleRoute, schedule + "nightly", nil, http.StatusNoContent, adminclient.AuditRecord{Action: "schedule.delete", Target: "nightly", VersionBefore: 2}},
		{deleteScheduleRoute, schedule + "nightly", nil, http.StatusNoContent, adminclient.AuditRecord{}},

		{cancelTaskRoute, suite.PathCancel(w.withdrawn), map[string]any{"reason": "a wrong batch"}, http.StatusOK, adminclient.AuditRecord{Action: "task.cancel", Target: w.withdrawn, Detail: map[string]any{"command": "WITHDRAWN", "status": "PENDING", "reason": "a wrong batch"}}},
		{cancelTaskRoute, suite.PathCancel(w.withdrawn), map[string]any{"reason": "me too"}, http.StatusOK, adminclient.AuditRecord{}},
		{cancelTaskRoute, suite.PathCancel(w.held), nil, http.StatusOK, adminclient.AuditRecord{Action: "task.cancel", Target: w.held, Detail: map[string]any{"command": "HELD", "status": "IN_PROGRESS"}}},
		{cancelTaskRoute, suite.PathCancel(w.held), nil, http.StatusOK, adminclient.AuditRecord{}},
		{cancelTaskRoute, suite.PathCancel(w.dead[0]), nil, http.StatusConflict, refusal("task.cancel", w.dead[0], "task_already_finished", map[string]any{"command": "DEAD", "status": "FAILED"})},
		{cancelTaskRoute, suite.PathCancel("no-such-task"), nil, http.StatusNotFound, refusal("task.cancel", "no-such-task", "task_not_found", nil)},
		{cancelTaskRoute, suite.PathCancel(w.held), map[string]any{"reason": strings.Repeat("x", 1025)}, http.StatusBadRequest, adminclient.AuditRecord{}},

		{requeueTaskRoute, suite.PathAdminTask(w.dead[0]) + "/requeue", nil, http.StatusOK, adminclient.AuditRecord{Action: "task.requeue", Target: w.dead[0], Detail: forDead}},
		{requeueTaskRoute, suite.PathAdminTask(w.dead[0]) + "/requeue", nil, http.StatusConflict, refusal("task.requeue", w.dead[0], "task_not_in_dlq", forDead)},
		{requeueDLQRoute, queue + "dlq/requeue?limit=1", nil, http.StatusOK, adminclient.AuditRecord{Action: "dlq.requeue", Target: "DEAD", Detail: map[string]any{"requeued": 1, "remaining": true}}},
		{requeueDLQRoute, queue + "dlq/requeue", nil, http.StatusOK, adminclient.AuditRecord{Action: "dlq.requeue", Target: "DEAD", Detail: map[string]any{"requeued": 1, "remaining": false}}},
		{requeueDLQRoute, queue + "dlq/requeue", nil, http.StatusOK, adminclient.AuditRecord{}},

		{pauseQueueRoute, queue + "pause", map[string]any{"reason": " bad deploy "}, http.StatusOK, adminclient.AuditRecord{Action: "queue.pause", Target: "DEAD", Detail: map[string]any{"reason": "bad deploy"}}},
		{pauseQueueRoute, queue + "pause", map[string]any{"reason": "me too"}, http.StatusOK, adminclient.AuditRecord{}},
		{resumeQueueRoute, queue + "resume", nil, http.StatusOK, adminclient.AuditRecord{Action: "queue.resume", Target: "DEAD"}},
		{resumeQueueRoute, queue + "resume", map[string]any{"reason": "me too"}, http.StatusOK, adminclient.AuditRecord{}},
		{pauseQueueRoute, queue + "pause", map[string]any{"reason": strings.Repeat("x", 501)}, http.StatusBadRequest, adminclient.AuditRecord{}},

		// The three requeued tasks are ready.
		{purgeQueueRoute, purge + "&limit=1", nil, http.StatusOK, purged(1, true)},
		{purgeQueueRoute, purge, nil, http.StatusOK, purged(2, false)},
		{purgeQueueRoute, purge, nil, http.StatusOK, adminclient.AuditRecord{}},
		{purgeQueueRoute, queue + "purge?state=inprogress", nil, http.StatusBadRequest, adminclient.AuditRecord{}},

		{redeliverRoute, "/v1/codeq/admin/callbacks/" + w.unheard + "/redeliver", nil, http.StatusAccepted, adminclient.AuditRecord{Action: "callback.redeliver", Target: w.unheard, Detail: map[string]any{"taskId": w.done}}},
		{redeliverRoute, "/v1/codeq/admin/callbacks/" + unheardOf + "/redeliver", nil, http.StatusNotFound, refusal("callback.redeliver", unheardOf, "not_found", nil)},

		{deleteTaskRoute, suite.PathAdminTask(w.waiting), nil, http.StatusNoContent, adminclient.AuditRecord{Action: "task.delete", Target: w.waiting, Detail: map[string]any{"command": "WAITING", "status": "PENDING"}}},
		{deleteTaskRoute, suite.PathAdminTask(w.done), nil, http.StatusNoContent, adminclient.AuditRecord{Action: "task.delete", Target: w.done, Detail: map[string]any{"command": "DONE", "status": "COMPLETED"}}},
		{deleteTaskRoute, suite.PathAdminTask(w.waiting), nil, http.StatusNotFound, refusal("task.delete", w.waiting, "task_not_found", nil)},
		{deleteTaskRoute, suite.PathAdminTask(w.held), nil, http.StatusConflict, refusal("task.delete", w.held, "task_in_progress", map[string]any{"command": "HELD"})},
	}
}

// recordOf completes the record of a step with what is only known once its
// request was answered with r. The ID and the time are those of the newest record
// in trail.
func (w *auditWorld) recordOf(step auditStep, request string, r suite.ApiResult, trail []adminclient.AuditRecord) adminclient.AuditRecord {
	w.T.Helper()
	record := step.record
	record.TenantID, record.Actor, record.RequestID = "tenant-a", suite.AdminSubject("tenant-a"), request
	if record.Outcome == "" {
		record.Outcome = "succeeded"
	}
	if step.route == runScheduleRoute && step.status == http.StatusAccepted {
		record.Detail["taskId"] = r.Body["id"]
	}
	if len(trail) == 0 {
		return record
	}
	record.ID, record.At = trail[0].ID, trail[0].At
	if since := time.Since(record.At); since < 0 || since > time.Minute || record.ID == "" {
		w.T.Errorf("%s, %s: the record has the ID %q and the time %s", request, step.route, record.ID, record.At)
	}
	return record
}

// TestEveryAdminWriteLeavesOneRecord sends every administrative write of the API, and
// compares the trail with what each of them did. It then starts the server again, which has
// the same trail.
func TestEveryAdminWriteLeavesOneRecord(t *testing.T) {
	t.Parallel()
	w := newAuditWorld(t)
	cutoff := w.old()
	w.fill()

	sent := map[string]bool{}
	want := w.Trail(w.admin, "") // of the topic for the old task
	for i, step := range w.steps(cutoff) {
		sent[step.route] = true
		method, _, _ := strings.Cut(step.route, " ")
		request := "request-" + strconv.Itoa(i)
		label := request + ", " + method + " " + step.path
		r := w.CallWith(method, step.path, w.admin, step.body, "X-Request-Id", request)
		w.Expect(r, step.status, "", label)
		got := w.Trail(w.admin, "")
		if step.record.Action != "" {
			want = append([]adminclient.AuditRecord{w.recordOf(step, request, r, got)}, want...)
		}
		if a, b := jsonOf(t, got), jsonOf(t, want); a != b {
			t.Fatalf("%s: the trail is\n%s\nwant\n%s", label, a, b)
		}
	}
	for route, path := range clusterWrites {
		sent[route] = true
		method, _, _ := strings.Cut(route, " ")
		w.Expect(w.Call(method, path, w.admin, nil), http.StatusForbidden, "", route)
	}
	for _, route := range adminWrites(t) {
		if !sent[route] {
			t.Errorf("%s: the test does not send it; add its steps to auditWorld.steps", route)
		}
	}
	for name, token := range map[string]string{"no scope": w.producer, "no administrator": w.worker, "no token": "wrong"} {
		if r := w.Call(http.MethodDelete, suite.PathAdminTask(w.held), token, nil); r.Status != http.StatusForbidden && r.Status != http.StatusUnauthorized {
			t.Errorf("%s: %d %s", name, r.Status, r.Raw)
		}
	}
	if got := w.Trail(w.admin, ""); len(got) != len(want) {
		t.Fatalf("a request that was not let in left a record: %+v", got[0])
	}
	suite.ExpectDocumentedFacts(t, want)

	// The next server on the same directory reads what the first one wrote.
	w.Reboot()
	if a, b := jsonOf(t, w.Trail(w.admin, "")), jsonOf(t, want); a != b {
		t.Fatalf("after a restart the trail is\n%s\nwant\n%s", a, b)
	}
}

// TestOnlyTheCancelOfAnAdministratorIsRecorded: producers withdraw their tasks
// with the same request, and nobody administers anything then, nor when a worker
// lets go of a task that somebody asked to cancel.
func TestOnlyTheCancelOfAnAdministratorIsRecorded(t *testing.T) {
	t.Parallel()
	const command = "WITHDRAWN"
	s := suite.New(t)
	producer, operations := s.ProducerToken("tenant-a"), s.ScopedToken("tenant-a", []string{"codeq:tasks:cancel"}, nil)
	cancel := func(token, id string, status int) {
		t.Helper()
		s.Expect(s.Call(http.MethodPost, suite.PathCancel(id), token, nil), status, "", "cancel")
	}
	cancel(producer, s.CreateTask(producer, command), http.StatusOK)
	cancel(producer, "no-such-task", http.StatusNotFound)
	if got := s.Trail(s.AdminToken("tenant-a"), ""); len(got) != 0 {
		t.Fatalf("a producer that withdraws its tasks left %+v", got)
	}

	held, worker := s.CreateTask(producer, command), s.WorkerToken("tenant-a", "worker")
	claim := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}})
	if s.Expect(claim, http.StatusOK, "", "claim"); claim.Body["id"] != held {
		t.Fatalf("claimed %s, want %s", claim.Raw, held)
	}
	cancel(operations, held, http.StatusOK)
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+held+"/nack", worker, map[string]any{}), http.StatusOK, "", "nack")
	if r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+held, producer, nil); r.Body["status"] != "CANCELLED" {
		t.Fatalf("the task is %s, want it cancelled", r.Raw)
	}
	got := s.Trail(s.AdminToken("tenant-a"), "")
	if len(got) != 1 || got[0].Action != "task.cancel" || got[0].Target != held || got[0].Actor != "api-key-of-tenant-a" || got[0].Detail["status"] != "IN_PROGRESS" {
		t.Fatalf("the trail has %+v, want the cancel of %s by the API key", got, held)
	}
}

// TestAnOperatorReadsTheTrailOfEveryTenant: with ?allTenants=true the trails of
// all tenants are one, page by page, and a filter goes through all of it. The
// cursor of an operator shows a tenant nothing but its own trail.
func TestAnOperatorReadsTheTrailOfEveryTenant(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	adminA, adminB := s.AdminToken("tenant-a"), s.AdminToken("tenant-b")
	for i, admin := range []string{adminA, adminB, adminA, adminB} {
		r := s.Call(http.MethodPut, "/v1/codeq/admin/topics/topic-"+strconv.Itoa(i), admin, suite.TopicBody(20))
		s.Expect(r, http.StatusCreated, "", "topic")
	}
	operator := s.ScopedToken("platform", []string{"codeq:operator"}, nil)
	var seen []string
	cursor, middle := "", ""
	for {
		r := s.Call(http.MethodGet, "/v1/codeq/admin/audit?allTenants=true&limit=1&cursor="+cursor, operator, nil)
		s.Expect(r, http.StatusOK, "", "page of every tenant")
		var page adminclient.AuditPage
		if err := json.Unmarshal([]byte(r.Raw), &page); err != nil {
			t.Fatal(err)
		}
		for _, record := range page.Records {
			seen = append(seen, record.TenantID+" "+record.Target)
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
		if middle == "" {
			middle = cursor
		}
	}
	if want := []string{"tenant-b topic-3", "tenant-a topic-2", "tenant-b topic-1", "tenant-a topic-0"}; !slices.Equal(seen, want) {
		t.Fatalf("the operator read %q, want %q", seen, want)
	}
	if got := s.Trail(operator, "&allTenants=true&action=topic.upsert&target=TOPIC-1"); len(got) != 1 || got[0].TenantID != "tenant-b" {
		t.Fatalf("the filter selected %+v, want the one record of tenant B", got)
	}
	if got := s.Trail(operator, "&allTenants=true&actor="+suite.AdminSubject("tenant-b")); len(got) != 2 || got[0].Target != "topic-3" || got[1].Target != "topic-1" {
		t.Fatalf("the actor selected %+v, want the two records of tenant B's administrator", got)
	}
	for _, record := range append(s.Trail(adminA, "&cursor="+middle), s.Trail(adminA, "")...) {
		if record.TenantID != "tenant-a" {
			t.Fatalf("tenant A read %+v", record)
		}
	}
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/audit?allTenants=true", adminA, nil), http.StatusForbidden, "forbidden", "every tenant as an administrator of one")
}

// TestTheTrailOutlivesItsLeader sends every action through a follower of a
// three-node cluster. The leader writes the one record, with the caller and
// the request that the follower saw, and every node has the same trail. Once
// the leader is gone, the next one goes on with it.
func TestTheTrailOutlivesItsLeader(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed() // for the cancel
	leader := c.WaitLeaderOfAll(30 * time.Second)
	follower := c.Others(leader)[0]
	send := func(node int, method, path string, body any, request string, status int) {
		t.Helper()
		c.Expect(c.Call(node, method, path, "dev-token", body, map[string]string{"X-Request-Id": request}), status, "", request)
	}
	// trail waits until a node has n records and returns its answer.
	trail := func(node, n int) string {
		t.Helper()
		var r suite.FwdResp
		wait.Until(t, wait.DefaultTimeout, "the records on "+c.Nodes[node].ID, func() bool {
			r = c.Call(node, http.MethodGet, "/v1/codeq/admin/audit", "dev-token", nil, nil)
			return r.Status == http.StatusOK && len(suite.RecordsOf(t, r.Raw)) >= n
		})
		return r.Raw
	}

	topic := "/v1/codeq/admin/topics/billing"
	send(follower, http.MethodPut, topic, suite.TopicBody(20), "create", http.StatusCreated)
	send(follower, http.MethodDelete, suite.PathAdminTask("no-such-task"), nil, "refused", http.StatusNotFound)
	dead := c.Call(follower, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1, "maxAttempts": 1}, nil)
	c.Expect(dead, http.StatusAccepted, "", "create a task")
	c.Expect(c.Claim(follower, "dev-token", 0), http.StatusOK, "", "claim it")
	send(follower, http.MethodPost, "/v1/codeq/tasks/"+dead.Body["id"].(string)+"/nack", map[string]any{}, "nack", http.StatusOK)
	send(follower, http.MethodPost, "/v1/codeq/admin/queues/GENERATE_MASTER/dlq/requeue", nil, "bulk", http.StatusOK)
	send(follower, http.MethodPost, suite.PathCancel(dead.Body["id"].(string)), nil, "cancel", http.StatusOK)

	first := trail(leader, 4)
	for _, node := range c.Others(leader) {
		if got := trail(node, 4); got != first {
			t.Fatalf("%s has the trail\n%s\nthe leader has\n%s", c.Nodes[node].ID, got, first)
		}
	}
	var requests []string
	for _, record := range suite.RecordsOf(t, first) {
		requests = append(requests, record.RequestID+" "+string(record.Outcome))
		if record.Actor != "producer-dev" || record.TenantID != "dev-tenant" {
			t.Errorf("the record %+v does not name the caller", record)
		}
	}
	if want := []string{"cancel succeeded", "bulk succeeded", "refused refused", "create succeeded"}; !slices.Equal(requests, want) {
		t.Fatalf("the trail has %q, want %q", requests, want)
	}

	c.Nodes[leader].Close()
	next := c.WaitLeaderOfAll(30 * time.Second)
	wait.Until(t, wait.DefaultTimeout, "the next leader to take a write", func() bool {
		return c.Call(next, http.MethodPut, topic, "dev-token", suite.TopicBody(30), map[string]string{"X-Request-Id": "change"}).Status == http.StatusOK
	})
	for _, node := range append(c.Others(next), next) {
		after := suite.RecordsOf(t, trail(node, 5))
		if after[0].RequestID != "change" || after[0].VersionBefore != 1 || after[0].VersionAfter != 2 {
			t.Errorf("the newest record on %s is %+v", c.Nodes[node].ID, after[0])
		}
		if got, want := jsonOf(t, after[1:]), jsonOf(t, suite.RecordsOf(t, first)); got != want {
			t.Errorf("%s has the trail\n%s\nafter the leader left, it was\n%s", c.Nodes[node].ID, got, want)
		}
	}
}
