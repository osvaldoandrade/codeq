package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The audit trail over the real server (#790): which request leaves which
// record, what a record never holds, and what becomes of the trail when a node
// restarts and when the leader changes.

const (
	pathAudit = pathAdmin + "/audit"
	// auditSecret is in every payload, result, webhook and key of the tasks, and
	// in the reason of each worker that failed one.
	auditSecret = "kept-out-of-the-trail"
)

// stop ends the server before its test does, so another one can open its data.
func (s *bindingSuite) stop() {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.app.TracingShutdown(ctx); err != nil {
		s.t.Fatal(err)
	}
	s.app.TracingShutdown = func(context.Context) error { return nil } // the suite calls it once more
}

// trail reads every record that token may see, the newest first.
func (s *bindingSuite) trail(token, query string) []audit.Record {
	s.t.Helper()
	r := s.call(http.MethodGet, pathAudit+"?limit=500"+query, token, nil)
	s.expect(r, http.StatusOK, "", "read the trail")
	return recordsOf(s.t, r.raw)
}

func recordsOf(t *testing.T, body string) []audit.Record {
	t.Helper()
	var page audit.Page
	if err := json.Unmarshal([]byte(body), &page); err != nil || page.NextCursor != "" {
		t.Fatalf("read the trail: %v in %s", err, body)
	}
	return page.Records
}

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
	record      audit.Record
}

// auditWorld is a server with tasks of tenant A in every state that an
// administrator can act on.
type auditWorld struct {
	*bindingSuite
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

func newAuditWorld(t *testing.T, prepare func(*config.Config)) *auditWorld {
	t.Helper()
	receiver := newEventReceiver(t, http.StatusServiceUnavailable)
	w := &auditWorld{bindingSuite: newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.ResultWebhookMaxAttempts = 1
		prepare(cfg)
	})}
	w.webhook = strings.Replace(receiver.url, "://", "://svc:"+auditSecret+"@", 1) + "/notify?key=" + auditSecret
	w.producer, w.worker, w.admin = w.producerToken(isoTenantA), w.workerToken(isoTenantA, "worker"), w.adminToken(isoTenantA)
	return w
}

// create makes a task that holds the secret in everything that a producer can
// write into it: its payload, its metadata, its webhook and its keys.
func (w *auditWorld) create(command string, maxAttempts int) string {
	w.t.Helper()
	r := w.call(http.MethodPost, pathTasks, w.producer, map[string]any{
		keyCommand: command, keyMaxAttempts: maxAttempts, keyPayload: map[string]any{"secret": auditSecret},
		keyMetadata: map[string]string{"note": auditSecret}, keyWebhook: w.webhook, keyConcurrencyKey: auditSecret,
		keyIdempotency: auditSecret + "-" + command + "-" + strconv.Itoa(len(w.dead)),
	})
	w.expect(r, http.StatusAccepted, "", "create "+command)
	id, _ := r.body[keyID].(string)
	return id
}

func (w *auditWorld) claim(command, id string) {
	w.t.Helper()
	r := w.call(http.MethodPost, pathClaim, w.worker, map[string]any{keyCommands: []string{command}, fwdLease: 600})
	w.expect(r, http.StatusOK, "", "claim "+command)
	if r.body[keyID] != id {
		w.t.Fatalf("claimed %v, want %s", r.body[keyID], id)
	}
}

func (w *auditWorld) fill() {
	w.t.Helper()
	for range 3 {
		id := w.create("DEAD", 1)
		w.claim("DEAD", id)
		w.expect(w.call(http.MethodPost, pathTasks+"/"+id+"/nack", w.worker, map[string]any{keyReason: auditSecret}), http.StatusOK, "", "nack")
		w.dead = append(w.dead, id)
	}
	w.waiting, w.withdrawn = w.create("WAITING", 3), w.create("WITHDRAWN", 3)
	w.held = w.create("HELD", 3)
	w.claim("HELD", w.held)
	w.done = w.create("DONE", 3)
	w.claim("DONE", w.done)
	result := map[string]any{keyStatus: statusCompleted, keyResult: map[string]any{"secret": auditSecret}}
	w.expect(w.call(http.MethodPost, pathTasks+"/"+w.done+"/result", w.worker, result), http.StatusOK, "", "finish")
	w.unheard = w.givenUp(w.admin, w.done)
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
	takesBackup:   pathBackup,
	addsMember:    pathMembers,
	removesMember: pathMembers + "/node-4",
	movesLead:     pathTransfer,
	keepsRecord:   pathAdmin + "/cluster/node/transferred",
}

// steps uses every administrative write in every way that ends differently for
// the trail.
func (w *auditWorld) steps(cutoff string) []auditStep {
	const removal = "?deletionPolicy=Delete"
	topic, schedule := pathAdmin+"/topics/", pathAdmin+"/schedules/"
	nightly := func(paused bool) map[string]any {
		return map[string]any{
			keyCron: "0 0 29 2 *", keyCommand: "NIGHTLY", "paused": paused, keyPayload: map[string]any{"secret": auditSecret},
			keyWebhook: w.webhook,
		}
	}
	never := nightly(false)
	never[keyCron] = "never"
	const unheardOf = "evt-0123456789abcdef-no-such-task"
	forDead, queue := map[string]any{"command": "DEAD"}, pathAdminQueues+"/DEAD/"
	purge := queue + "purge?state=ready"
	purged := func(n int, remaining bool) audit.Record {
		return audit.Record{Action: audit.QueuePurge, Target: "DEAD", Detail: map[string]any{"state": "ready", "purged": n, "remaining": remaining}}
	}
	refusal := func(action audit.Action, target, code string, detail map[string]any) audit.Record {
		return audit.Record{Action: action, Target: target, Outcome: audit.Refused, Code: code, Detail: detail}
	}
	ledger := topic + "billing/subscriptions/ledger"
	message := map[string]any{keyPayload: map[string]any{"secret": auditSecret}, keyMetadata: map[string]string{"note": auditSecret}, keyWebhook: w.webhook}
	return []auditStep{
		// The server's own sweep takes the same task half a minute after the
		// start, so this comes first.
		{cleanupRoute, pathCleanup, map[string]any{keyBefore: cutoff}, http.StatusOK, audit.Record{Action: audit.TaskCleanup, Detail: map[string]any{"before": cutoff, "deleted": 1}}},
		{cleanupRoute, pathCleanup, nil, http.StatusOK, audit.Record{}},
		{cleanupRoute, pathCleanup, map[string]any{keyBefore: "2999-01-01T00:00:00Z"}, http.StatusBadRequest, audit.Record{}},

		{putTopicRoute, topic + "billing", topicBody(20), http.StatusCreated, audit.Record{Action: audit.TopicUpsert, Target: "billing", VersionAfter: 1}},
		{putTopicRoute, topic + "billing", topicBody(20), http.StatusOK, audit.Record{}},
		{putTopicRoute, topic + "billing", topicBody(30), http.StatusOK, audit.Record{Action: audit.TopicUpsert, Target: "billing", VersionBefore: 1, VersionAfter: 2}},
		{putTopicRoute, topic + "Not_A_Topic", topicBody(20), http.StatusUnprocessableEntity, refusal(audit.TopicUpsert, "Not_A_Topic", "validation_failed", nil)},
		{putTopicRoute, topic + "billing", json.RawMessage(`[1]`), http.StatusBadRequest, audit.Record{}},

		{putSubscriptionRoute, ledger, topicBody(20), http.StatusCreated, audit.Record{Action: audit.SubscriptionUpsert, Target: "billing:ledger", VersionAfter: 1}},
		{putSubscriptionRoute, ledger, topicBody(20), http.StatusOK, audit.Record{}},
		{putSubscriptionRoute, ledger, topicBody(30), http.StatusOK, audit.Record{Action: audit.SubscriptionUpsert, Target: "billing:ledger", VersionBefore: 1, VersionAfter: 2}},
		{putSubscriptionRoute, topic + "billing/subscriptions/Not_A_Name", topicBody(20), http.StatusUnprocessableEntity, refusal(audit.SubscriptionUpsert, "billing:Not_A_Name", "validation_failed", nil)},
		{putSubscriptionRoute, topic + "shipping/subscriptions/ledger", topicBody(20), http.StatusNotFound, refusal(audit.SubscriptionUpsert, "shipping:ledger", "not_found", nil)},
		{putSubscriptionRoute, ledger, json.RawMessage(`[1]`), http.StatusBadRequest, audit.Record{}},
		{deleteTopicRoute, topic + "billing" + removal, nil, http.StatusConflict, refusal(audit.TopicDelete, "billing", "topic_in_use", nil)},
		{publishRoute, publishPath("billing"), message, http.StatusAccepted, audit.Record{}},
		{deleteSubscriptionRoute, ledger + removal, nil, http.StatusConflict, refusal(audit.SubscriptionDelete, "billing:ledger", "subscription_in_use", map[string]any{"purged": 0})},
		{deleteSubscriptionRoute, ledger + removal + "&purge=true", nil, http.StatusNoContent, audit.Record{Action: audit.SubscriptionDelete, Target: "billing:ledger", VersionBefore: 2, Detail: map[string]any{"purged": 1}}},
		{deleteSubscriptionRoute, ledger + removal + "&purge=true", nil, http.StatusNoContent, audit.Record{}},
		{deleteSubscriptionRoute, ledger, nil, http.StatusBadRequest, audit.Record{}},

		{deleteTopicRoute, topic + "billing" + removal, nil, http.StatusNoContent, audit.Record{Action: audit.TopicDelete, Target: "billing", VersionBefore: 2}},
		{deleteTopicRoute, topic + "billing" + removal, nil, http.StatusNoContent, audit.Record{}},

		{putScheduleRoute, schedule + "nightly", nightly(false), http.StatusCreated, audit.Record{Action: audit.ScheduleUpsert, Target: "nightly", VersionAfter: 1, Detail: map[string]any{"command": "NIGHTLY", "paused": false}}},
		{putScheduleRoute, schedule + "nightly", nightly(true), http.StatusOK, audit.Record{Action: audit.ScheduleUpsert, Target: "nightly", VersionBefore: 1, VersionAfter: 2, Detail: map[string]any{"command": "NIGHTLY", "paused": true}}},
		{putScheduleRoute, schedule + "nightly", never, http.StatusUnprocessableEntity, refusal(audit.ScheduleUpsert, "nightly", "validation_failed", nil)},
		// The answer names the task.
		{runScheduleRoute, schedule + "nightly/run", nil, http.StatusAccepted, audit.Record{Action: audit.ScheduleRun, Target: "nightly", Detail: map[string]any{"command": "NIGHTLY", "taskId": ""}}},
		{runScheduleRoute, schedule + "weekly/run", nil, http.StatusNotFound, refusal(audit.ScheduleRun, "weekly", "not_found", nil)},
		{deleteScheduleRoute, schedule + "nightly", nil, http.StatusNoContent, audit.Record{Action: audit.ScheduleDelete, Target: "nightly", VersionBefore: 2}},
		{deleteScheduleRoute, schedule + "nightly", nil, http.StatusNoContent, audit.Record{}},

		{cancelTaskRoute, pathCancel(w.withdrawn), map[string]any{keyReason: "a wrong batch"}, http.StatusOK, audit.Record{Action: audit.TaskCancel, Target: w.withdrawn, Detail: map[string]any{"command": "WITHDRAWN", "status": "PENDING", "reason": "a wrong batch"}}},
		{cancelTaskRoute, pathCancel(w.withdrawn), map[string]any{keyReason: "me too"}, http.StatusOK, audit.Record{}},
		{cancelTaskRoute, pathCancel(w.held), nil, http.StatusOK, audit.Record{Action: audit.TaskCancel, Target: w.held, Detail: map[string]any{"command": "HELD", "status": "IN_PROGRESS"}}},
		{cancelTaskRoute, pathCancel(w.held), nil, http.StatusOK, audit.Record{}},
		{cancelTaskRoute, pathCancel(w.dead[0]), nil, http.StatusConflict, refusal(audit.TaskCancel, w.dead[0], "task_already_finished", map[string]any{"command": "DEAD", "status": "FAILED"})},
		{cancelTaskRoute, pathCancel("no-such-task"), nil, http.StatusNotFound, refusal(audit.TaskCancel, "no-such-task", "task_not_found", nil)},
		{cancelTaskRoute, pathCancel(w.held), map[string]any{keyReason: strings.Repeat("x", 1025)}, http.StatusBadRequest, audit.Record{}},

		{requeueTaskRoute, pathAdminTask(w.dead[0]) + "/requeue", nil, http.StatusOK, audit.Record{Action: audit.TaskRequeue, Target: w.dead[0], Detail: forDead}},
		{requeueTaskRoute, pathAdminTask(w.dead[0]) + "/requeue", nil, http.StatusConflict, refusal(audit.TaskRequeue, w.dead[0], "task_not_in_dlq", forDead)},
		{requeueDLQRoute, queue + "dlq/requeue?limit=1", nil, http.StatusOK, audit.Record{Action: audit.DLQRequeue, Target: "DEAD", Detail: map[string]any{"requeued": 1, "remaining": true}}},
		{requeueDLQRoute, queue + "dlq/requeue", nil, http.StatusOK, audit.Record{Action: audit.DLQRequeue, Target: "DEAD", Detail: map[string]any{"requeued": 1, "remaining": false}}},
		{requeueDLQRoute, queue + "dlq/requeue", nil, http.StatusOK, audit.Record{}},

		{pauseQueueRoute, queue + pauseAction, map[string]any{keyReason: " bad deploy "}, http.StatusOK, audit.Record{Action: audit.QueuePause, Target: "DEAD", Detail: map[string]any{"reason": "bad deploy"}}},
		{pauseQueueRoute, queue + pauseAction, map[string]any{keyReason: "me too"}, http.StatusOK, audit.Record{}},
		{resumeQueueRoute, queue + endOfPause, nil, http.StatusOK, audit.Record{Action: audit.QueueResume, Target: "DEAD"}},
		{resumeQueueRoute, queue + endOfPause, map[string]any{keyReason: "me too"}, http.StatusOK, audit.Record{}},
		{pauseQueueRoute, queue + pauseAction, map[string]any{keyReason: strings.Repeat("x", 501)}, http.StatusBadRequest, audit.Record{}},

		// The three requeued tasks are ready.
		{purgeQueueRoute, purge + "&limit=1", nil, http.StatusOK, purged(1, true)},
		{purgeQueueRoute, purge, nil, http.StatusOK, purged(2, false)},
		{purgeQueueRoute, purge, nil, http.StatusOK, audit.Record{}},
		{purgeQueueRoute, queue + "purge?state=inprogress", nil, http.StatusBadRequest, audit.Record{}},

		{redeliverRoute, pathCallbacks + "/" + w.unheard + "/redeliver", nil, http.StatusAccepted, audit.Record{Action: audit.CallbackRedeliver, Target: w.unheard, Detail: map[string]any{"taskId": w.done}}},
		{redeliverRoute, pathCallbacks + "/" + unheardOf + "/redeliver", nil, http.StatusNotFound, refusal(audit.CallbackRedeliver, unheardOf, "not_found", nil)},

		{deleteTaskRoute, pathAdminTask(w.waiting), nil, http.StatusNoContent, audit.Record{Action: audit.TaskDelete, Target: w.waiting, Detail: map[string]any{"command": "WAITING", "status": "PENDING"}}},
		{deleteTaskRoute, pathAdminTask(w.done), nil, http.StatusNoContent, audit.Record{Action: audit.TaskDelete, Target: w.done, Detail: map[string]any{"command": "DONE", "status": "COMPLETED"}}},
		{deleteTaskRoute, pathAdminTask(w.waiting), nil, http.StatusNotFound, refusal(audit.TaskDelete, w.waiting, "task_not_found", nil)},
		{deleteTaskRoute, pathAdminTask(w.held), nil, http.StatusConflict, refusal(audit.TaskDelete, w.held, "task_in_progress", map[string]any{"command": "HELD"})},
	}
}

// recordOf completes the record of a step with what is only known once its
// request was answered with r. The ID and the time are those of the newest record
// in trail.
func (w *auditWorld) recordOf(step auditStep, request string, r apiResult, trail []audit.Record) audit.Record {
	w.t.Helper()
	record := step.record
	record.TenantID, record.Actor, record.RequestID = isoTenantA, adminSubject(isoTenantA), request
	if record.Outcome == "" {
		record.Outcome = audit.Succeeded
	}
	if step.route == runScheduleRoute && step.status == http.StatusAccepted {
		record.Detail["taskId"] = r.body[keyID]
	}
	if len(trail) == 0 {
		return record
	}
	record.ID, record.At = trail[0].ID, trail[0].At
	if since := time.Since(record.At); since < 0 || since > time.Minute || record.ID == "" {
		w.t.Errorf("%s, %s: the record has the ID %q and the time %s", request, step.route, record.ID, record.At)
	}
	return record
}

// TestEveryAdminWriteLeavesOneRecord sends every administrative write that the
// server has registered, and compares the trail with what each of them did. It
// then opens the store, where no record may hold a secret, and starts another
// server on it, which has the same trail.
func TestEveryAdminWriteLeavesOneRecord(t *testing.T) {
	var data json.RawMessage
	started := time.Now()
	w := newAuditWorld(t, func(cfg *config.Config) {
		seedTaskFinishedLongAgo(t, cfg, "OLD", isoTenantA, domain.StatusCompleted)
		data = cfg.PersistenceConfig
	})
	w.fill()

	sent := map[string]bool{}
	var want []audit.Record
	for i, step := range w.steps(time.Now().UTC().Format(time.RFC3339)) {
		sent[step.route] = true
		method, _, _ := strings.Cut(step.route, " ")
		request := "request-" + strconv.Itoa(i)
		label := request + ", " + method + " " + step.path
		r := w.callWith(method, step.path, w.admin, step.body, "X-Request-Id", request)
		w.expect(r, step.status, "", label)
		if step.record.Action == audit.TaskCleanup && r.body[keyDeleted] == float64(0) && time.Since(started) > backgroundCleanupEvery {
			t.Log("the server's own sweep ran before the cleanup, which then had nothing to record")
			continue
		}
		got := w.trail(w.admin, "")
		if step.record.Action != "" {
			want = append([]audit.Record{w.recordOf(step, request, r, got)}, want...)
		}
		if a, b := jsonOf(t, got), jsonOf(t, want); a != b {
			t.Fatalf("%s: the trail is\n%s\nwant\n%s", label, a, b)
		}
	}
	for route, path := range clusterWrites {
		sent[route] = true
		method, _, _ := strings.Cut(route, " ")
		w.expect(w.call(method, path, w.admin, nil), http.StatusForbidden, "", route)
	}
	for _, route := range adminWrites(w.engine.Routes()) {
		if !sent[route.Method+" "+route.Path] {
			t.Errorf("%s %s: the test does not send it; add its steps to auditWorld.steps", route.Method, route.Path)
		}
	}
	for name, token := range map[string]string{"no scope": w.producer, "no administrator": w.worker, "no token": "wrong"} {
		if r := w.call(http.MethodDelete, pathAdminTask(w.held), token, nil); r.status != http.StatusForbidden && r.status != http.StatusUnauthorized {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if got := w.trail(w.admin, ""); len(got) != len(want) {
		t.Fatalf("a request that was not let in left a record: %+v", got[0])
	}
	expectDocumentedFacts(t, want)
	w.expectNoSecretIn(data, len(want))

	// The next server on the same directory reads what the first one wrote.
	again := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.PersistenceConfig = data })
	if a, b := jsonOf(t, again.trail(again.adminToken(isoTenantA), "")), jsonOf(t, want); a != b {
		t.Fatalf("after a restart the trail is\n%s\nwant\n%s", a, b)
	}
}

// expectDocumentedFacts holds the detail of each record to the row of its action.
func expectDocumentedFacts(t *testing.T, records []audit.Record) {
	t.Helper()
	rows, _ := documentedActions(t)
	for _, record := range records {
		for fact := range record.Detail {
			if !strings.Contains(rows[record.Action], "`"+fact+"`") {
				t.Errorf("docs/audit.md does not say that the detail of %s has %q", record.Action, fact)
			}
		}
	}
}

// auditFields are the fields that a record may have, and auditFacts those of
// its detail. A field that is added needs a look at what it can hold.
var (
	auditFields = []string{"id", "at", "tenantId", "actor", "action", "target", "requestId", "outcome", "code", "versionBefore", "versionAfter", "detail"}
	auditFacts  = []string{"command", "taskId", "status", "paused", "reason", "state", "purged", "requeued", "deleted", "remaining", "before", "groups", "raftAddr", "force", "planned", "bytes"}
)

// expectNoSecretIn stops the server and reads the records as they are stored.
// A field that the API does not know would only show here.
func (w *auditWorld) expectNoSecretIn(data json.RawMessage, records int) {
	w.t.Helper()
	w.stop()

	secrets := []string{auditSecret, confSecret, w.admin, w.worker, "/notify"}
	found := 0
	suiteData(w.t, &config.Config{PersistenceConfig: data}, func(db *pebblestore.DB, _ *pebblestore.TaskRepository) {
		it, err := db.Iter([]byte("codeq/admin/audit/"), []byte("codeq/admin/audit0"))
		if err != nil {
			w.t.Fatal(err)
		}
		defer it.Close()
		for valid := it.First(); valid; valid = it.Next() {
			found++
			stored := string(it.Value())
			for _, secret := range secrets {
				if strings.Contains(stored, secret) {
					w.t.Errorf("a stored record holds %q: %s", secret, stored)
				}
			}
			var fields map[string]any
			if err := json.Unmarshal(it.Value(), &fields); err != nil {
				w.t.Fatal(err)
			}
			detail, _ := fields["detail"].(map[string]any)
			for name := range maps.Keys(fields) {
				if !slices.Contains(auditFields, name) {
					w.t.Errorf("a stored record has the field %q: %s", name, stored)
				}
			}
			for name, fact := range detail {
				_, isMap := fact.(map[string]any)
				_, isList := fact.([]any)
				if !slices.Contains(auditFacts, name) || isMap || isList {
					w.t.Errorf("the detail of a stored record has %q: %s", name, stored)
				}
			}
		}
	})
	if found != records {
		w.t.Errorf("the store has %d records, the API showed %d", found, records)
	}
}

// TestOnlyTheCancelOfAnAdministratorIsRecorded: producers withdraw their tasks
// with the same request, and nobody administers anything then, nor when a worker
// lets go of a task that somebody asked to cancel.
func TestOnlyTheCancelOfAnAdministratorIsRecorded(t *testing.T) {
	const command = "WITHDRAWN"
	s := newBindingSuite(t)
	producer, operations := s.producerToken(isoTenantA), s.scopedToken(isoTenantA, []string{auth.ScopeTasksCancel}, nil)
	cancel := func(token, id string, status int) {
		t.Helper()
		s.expect(s.call(http.MethodPost, pathCancel(id), token, nil), status, "", "cancel")
	}
	cancel(producer, s.createTask(producer, command), http.StatusOK)
	cancel(producer, "no-such-task", http.StatusNotFound)
	if got := s.trail(s.adminToken(isoTenantA), ""); len(got) != 0 {
		t.Fatalf("a producer that withdraws its tasks left %+v", got)
	}

	held, worker := s.createTask(producer, command), s.workerToken(isoTenantA, "worker")
	claim := s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}})
	if s.expect(claim, http.StatusOK, "", "claim"); claim.body[keyID] != held {
		t.Fatalf("claimed %s, want %s", claim.raw, held)
	}
	cancel(operations, held, http.StatusOK)
	s.expect(s.call(http.MethodPost, pathTasks+"/"+held+"/nack", worker, map[string]any{}), http.StatusOK, "", "nack")
	if r := s.call(http.MethodGet, pathTasks+"/"+held, producer, nil); r.body[keyStatus] != statusCancelled {
		t.Fatalf("the task is %s, want it cancelled", r.raw)
	}
	got := s.trail(s.adminToken(isoTenantA), "")
	if len(got) != 1 || got[0].Action != audit.TaskCancel || got[0].Target != held || got[0].Actor != "api-key-of-"+isoTenantA || got[0].Detail["status"] != statusInProgress {
		t.Fatalf("the trail has %+v, want the cancel of %s by the API key", got, held)
	}
}

// TestAnOperatorReadsTheTrailOfEveryTenant: with ?allTenants=true the trails of
// all tenants are one, page by page, and a filter goes through all of it. The
// cursor of an operator shows a tenant nothing but its own trail.
func TestAnOperatorReadsTheTrailOfEveryTenant(t *testing.T) {
	s := newBindingSuite(t)
	adminA, adminB := s.adminToken(isoTenantA), s.adminToken(isoTenantB)
	for i, admin := range []string{adminA, adminB, adminA, adminB} {
		r := s.call(http.MethodPut, pathAdmin+"/topics/topic-"+strconv.Itoa(i), admin, topicBody(20))
		s.expect(r, http.StatusCreated, "", "topic")
	}
	operator := s.scopedToken("platform", []string{"codeq:operator"}, nil)
	var seen []string
	cursor, middle := "", ""
	for {
		r := s.call(http.MethodGet, pathAudit+"?allTenants=true&limit=1&cursor="+cursor, operator, nil)
		s.expect(r, http.StatusOK, "", "page of every tenant")
		var page audit.Page
		if err := json.Unmarshal([]byte(r.raw), &page); err != nil {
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
	if got := s.trail(operator, "&allTenants=true&action=topic.upsert&target=TOPIC-1"); len(got) != 1 || got[0].TenantID != isoTenantB {
		t.Fatalf("the filter selected %+v, want the one record of tenant B", got)
	}
	if got := s.trail(operator, "&allTenants=true&actor="+adminSubject(isoTenantB)); len(got) != 2 || got[0].Target != "topic-3" || got[1].Target != "topic-1" {
		t.Fatalf("the actor selected %+v, want the two records of tenant B's administrator", got)
	}
	for _, record := range append(s.trail(adminA, "&cursor="+middle), s.trail(adminA, "")...) {
		if record.TenantID != isoTenantA {
			t.Fatalf("tenant A read %+v", record)
		}
	}
	s.expect(s.call(http.MethodGet, pathAudit+"?allTenants=true", adminA, nil), http.StatusForbidden, "forbidden", "every tenant as an administrator of one")
}

// TestActionsBelowTheAuditVersion: until every node knows the records an action
// works as it did, and the trail is empty. It starts with the first action of a
// server that has the version.
func TestActionsBelowTheAuditVersion(t *testing.T) {
	var data json.RawMessage
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		pinAt(int(clusterversion.AuditTrail.Since()) - 1)(cfg)
		data = cfg.PersistenceConfig
	})
	put := func(consumers, status int) {
		t.Helper()
		s.expect(s.call(http.MethodPut, pathAdmin+"/topics/billing", staticProducerTok, topicBody(consumers)), status, "", "put the topic")
	}
	put(20, http.StatusCreated)
	id := s.deadLetterE2E()
	s.expect(s.call(http.MethodPost, pathBulkDLQ, staticProducerTok, nil), http.StatusOK, "", "bulk requeue")
	s.expectTaskStatus(id, "PENDING")
	if r := s.call(http.MethodGet, pathAudit, staticProducerTok, nil); r.status != http.StatusOK || r.raw != `{"records":[]}` {
		t.Fatalf("the trail below its version: %d %s", r.status, r.raw)
	}
	s.stop()
	s = newBindingSuiteWith(t, func(cfg *config.Config) { cfg.PersistenceConfig = data })
	put(30, http.StatusOK)
	if got := s.trail(staticProducerTok, ""); len(got) != 1 || got[0].VersionBefore != 1 || got[0].VersionAfter != 2 {
		t.Fatalf("the trail after the version rose: %+v, want the second change alone", got)
	}
}

// TestTheReapersKeepTheTrailAsConfigured, and for the default when nothing is
// configured. The sweep itself is tested with the store.
func TestTheReapersKeepTheTrailAsConfigured(t *testing.T) {
	for seconds, want := range map[int]time.Duration{3600: time.Hour, 0: 90 * 24 * time.Hour} {
		rt := &pebbleRuntime{cfg: &config.Config{Audit: config.AuditConfig{RetentionSeconds: seconds}}}
		if got := rt.reaperOptions(nil).AuditRetention; got != want {
			t.Errorf("audit.retentionSeconds %d keeps a record for %s, want %s", seconds, got, want)
		}
	}
}

// brokenStore is a trail that cannot be written.
type brokenStore struct{ auditapp.Store }

func (brokenStore) Append(audit.Record) error { return errors.New("no space left") }

// TestAnActionStandsWithoutItsRecord: the client is told of what it did, not of
// the trail. The log and a counter tell the operator.
func TestAnActionStandsWithoutItsRecord(t *testing.T) {
	var log strings.Builder
	s := newBindingSuiteWith(t, func(*config.Config) {}, func(app *Application) {
		app.Audit = auditapp.NewTrail(brokenStore{}, func() bool { return true }, time.Now, slog.New(slog.NewJSONHandler(&log, nil)))
	})
	before := counterValue(t, "codeq_audit_write_failures_total")
	id := s.deadLetterE2E()
	if r := s.call(http.MethodPost, pathBulkDLQ, staticProducerTok, nil); r.status != http.StatusOK || r.raw != `{"requeued":1,"remaining":false}` {
		t.Fatalf("bulk requeue: %d %s", r.status, r.raw)
	}
	s.expectTaskStatus(id, "PENDING")
	if got := counterValue(t, "codeq_audit_write_failures_total") - before; got != 1 {
		t.Errorf("%v failures were counted, want 1", got)
	}
	for _, fact := range []string{`"level":"ERROR"`, `"event":"codeq_audit"`, `"action":"dlq.requeue"`, `"requeued":1`, `"actor":"codecloud-producer"`, `"error":"no space left"`} {
		if !strings.Contains(log.String(), fact) {
			t.Errorf("the log does not have %s: %s", fact, log.String())
		}
	}
}

// counterValue reads a counter of this process.
func counterValue(t *testing.T, name string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == name {
			return family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatalf("there is no metric %s", name)
	return 0
}

// TestTheTrailOutlivesItsLeader sends every action through a follower of a
// three-node cluster. The leader writes the one record, with the caller and
// the request that the follower saw, and every node has the same trail. Once
// the leader is gone, the next one goes on with it.
func TestTheTrailOutlivesItsLeader(t *testing.T) {
	parallelCluster(t)
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	c.waitClusterVersion(clusterversion.Build().Max) // for the cancel
	leader := c.waitLeaderOfAll(30 * time.Second)
	follower := c.others(leader)[0]
	send := func(node int, method, path string, body any, request string, status int) {
		t.Helper()
		c.expect(c.call(node, method, path, fwdToken, body, map[string]string{"X-Request-Id": request}), status, "", request)
	}
	// trail waits until a node has n records and returns its answer.
	trail := func(node, n int) string {
		t.Helper()
		var r fwdResp
		wait.Until(t, wait.DefaultTimeout, "the records on "+c.nodes[node].id, func() bool {
			r = c.call(node, http.MethodGet, pathAudit, fwdToken, nil, nil)
			return r.status == http.StatusOK && len(recordsOf(t, r.raw)) >= n
		})
		return r.raw
	}

	topic := pathAdmin + "/topics/billing"
	send(follower, http.MethodPut, topic, topicBody(20), "create", http.StatusCreated)
	send(follower, http.MethodDelete, pathAdminTask("no-such-task"), nil, "refused", http.StatusNotFound)
	dead := c.call(follower, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1, keyMaxAttempts: 1}, nil)
	c.expect(dead, http.StatusAccepted, "", "create a task")
	c.expect(c.claim(follower, fwdToken, 0), http.StatusOK, "", "claim it")
	send(follower, http.MethodPost, pathTasks+"/"+dead.body[keyID].(string)+"/nack", map[string]any{}, "nack", http.StatusOK)
	send(follower, http.MethodPost, pathAdminQueues+"/"+fwdCommand+"/dlq/requeue", nil, "bulk", http.StatusOK)
	send(follower, http.MethodPost, pathCancel(dead.body[keyID].(string)), nil, "cancel", http.StatusOK)

	first := trail(leader, 4)
	for _, node := range c.others(leader) {
		if got := trail(node, 4); got != first {
			t.Fatalf("%s has the trail\n%s\nthe leader has\n%s", c.nodes[node].id, got, first)
		}
	}
	var requests []string
	for _, record := range recordsOf(t, first) {
		requests = append(requests, record.RequestID+" "+string(record.Outcome))
		if record.Actor != "producer-dev" || record.TenantID != "dev-tenant" {
			t.Errorf("the record %+v does not name the caller", record)
		}
	}
	if want := []string{"cancel succeeded", "bulk succeeded", "refused refused", "create succeeded"}; !slices.Equal(requests, want) {
		t.Fatalf("the trail has %q, want %q", requests, want)
	}

	c.nodes[leader].stop()
	next := c.waitLeaderOfAll(30 * time.Second)
	wait.Until(t, wait.DefaultTimeout, "the next leader to take a write", func() bool {
		return c.call(next, http.MethodPut, topic, fwdToken, topicBody(30), map[string]string{"X-Request-Id": "change"}).status == http.StatusOK
	})
	for _, node := range append(c.others(next), next) {
		after := recordsOf(t, trail(node, 5))
		if after[0].RequestID != "change" || after[0].VersionBefore != 1 || after[0].VersionAfter != 2 {
			t.Errorf("the newest record on %s is %+v", c.nodes[node].id, after[0])
		}
		if got, want := jsonOf(t, after[1:]), jsonOf(t, recordsOf(t, first)); got != want {
			t.Errorf("%s has the trail\n%s\nafter the leader left, it was\n%s", c.nodes[node].id, got, want)
		}
	}
}
