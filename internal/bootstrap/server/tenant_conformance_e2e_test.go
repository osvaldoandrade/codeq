package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tenant-isolation conformance suite (ADR 0018 rule 8).
//
// It builds the real server, creates one of every kind of object as tenant A
// and then calls every registered route, and sends every stream message, as
// tenant B against those objects. B holds a valid producer, worker and
// administrator token and presents the worker ID tenant A's worker uses. The
// answer B gets must be the one it would get if the object did not exist:
// each case compares it with the same call for an object nobody created.
// Tenant A's objects, read back as tenant A after every case, must not have
// changed.
//
// The cases live in tables keyed by route and by stream message. A route or
// a message without a case fails the suite, so neither can be added without
// deciding what another tenant gets from it.

const (
	// confWorkerID is the worker identity of tenant A's worker. Tenant B's
	// worker presents the same one, in X-Worker-Id and in Hello: an identity is
	// a label inside a tenant.
	confWorkerID = "conf-worker"

	// One command per state, so a claim in the setup takes the task it means.
	confReady   = "conf-ready"
	confDelayed = "conf-delayed"
	confClaimed = "conf-claimed"
	confDead    = "conf-dead"
	confDone    = "conf-done"
	// confKeyed has two tasks with one concurrency key. The first is claimed, and
	// the second waits for it.
	confKeyed = "conf-keyed"
	// confOld is the command of tenant A's task whose retention has ended.
	confOld = "conf-old"
	// confUnused is a command no tenant has tasks for: what tenant B is told
	// about it is what it must be told about a command only tenant A uses.
	confUnused = "conf-unused"
	// confOwn is a command only tenant B creates tasks for.
	confOwn = "conf-own"

	// Tenant A has two topics and two schedules, so its listings have a second
	// page.
	confTopic         = "conf-topic"
	confOtherTopic    = "conf-topic-2"
	confSchedule      = "conf-schedule"
	confOtherSchedule = "conf-schedule-2"
	// confSubscription is a subscription of tenant A of its topic. A task waits in
	// its queue, confSubscribed. The other one came after the message, and is there
	// for the second page of their listing.
	confSubscription      = "conf-subscription"
	confOtherSubscription = "conf-subscription-2"
	confSubscribed        = confTopic + ":" + confSubscription
	// Keys and the task ID tenant A chose. Tenant B uses the same ones.
	confKey         = "conf-key"
	confStreamKey   = "conf-stream-key"
	confDedupe      = "conf-dedupe"
	confTaskID      = "conf-task-of-tenant-a"
	confConcurrency = "conf-concurrency"
	// confCopyID is the task that a message of tenant A became for its
	// subscription, and confMessageID the ID of a message of tenant B.
	confCopyID    = "conf-message-of-tenant-a:" + confSubscription
	confMessageID = "conf-message-of-tenant-b"
	// confSecret is in the payload of every task of tenant A.
	confSecret = "kept-from-other-tenants"

	taskReady    = "ready"
	taskReady2   = "second ready"
	taskStreamed = "ready, created on the stream"
	taskDelayed  = "delayed"
	taskClaimed  = "claimed"
	taskDead     = "dead-lettered"
	taskDone     = "finished"
	taskKeyed    = "claimed, with a concurrency key"
	taskParked   = "waiting for its concurrency key"
	taskCopy     = "ready, of a subscription"

	keyDedupe  = "deduplicationKey"
	keyTaskID  = "taskId"
	keyDelay   = "delaySeconds"
	codeTaskID = "task_id_conflict"

	// backgroundCleanupEvery is how often the server's own retention sweep
	// runs (the default of pebblestore.NewReaper); the first one runs this
	// long after the server started.
	backgroundCleanupEvery = 30 * time.Second
)

// confCommands are the commands tenant A has queued tasks for.
var confCommands = []string{confReady, confDelayed, confClaimed, confDead, confDone, confKeyed, confSubscribed}

// confListings are the queue listings that show tenant A's tasks.
var confListings = map[string]string{
	confReady: "ready", confDelayed: "delayed", confClaimed: "inProgress", confDead: "dlq", confDone: "completed", confKeyed: "ready", confSubscribed: "ready",
}

// isolationWorld is the server with tenant A's objects in it and the tokens
// of tenant B, who tries every route against them. Tenant C owns nothing.
type isolationWorld struct {
	*bindingSuite
	// root is the test that owns the world. bindingSuite.t is the case that
	// is running.
	root                       *testing.T
	producerA, workerA, adminA string
	producerB, workerB, adminB string
	adminC                     string
	// tasks are tenant A's tasks by state.
	tasks map[string]string
	// callbacks are the callbacks of tenant A that were given up, by what
	// became of their task. Their receiver refuses every one.
	callbacks map[string]string
	// pastRetention is a finished task of tenant A whose retention has
	// ended. The server's own sweep removes it sooner or later, so it is not
	// one of tasks.
	pastRetention string
	// opened is a time before the server started.
	opened time.Time
	// baseline is tenant A's view of its objects before tenant B acted.
	baseline map[string]string
}

func newIsolationWorld(t *testing.T) *isolationWorld {
	t.Helper()
	w := &isolationWorld{root: t, tasks: map[string]string{}, callbacks: map[string]string{}, opened: time.Now()}
	w.bindingSuite = newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.Console.Enabled = true
		w.pastRetention = seedTaskFinishedLongAgo(t, cfg, confOld, isoTenantA, domain.StatusCompleted)
		cfg.ResultWebhookMaxAttempts = 1
	})
	w.producerA, w.workerA, w.adminA = w.producerToken(isoTenantA), w.workerToken(isoTenantA, confWorkerID), w.adminToken(isoTenantA)
	w.producerB, w.workerB, w.adminB = w.producerToken(isoTenantB), w.workerToken(isoTenantB, "worker-of-tenant-b"), w.adminToken(isoTenantB)
	w.adminC = w.adminToken("tenant-c")

	w.tasks[taskReady] = w.createA(map[string]any{keyCommand: confReady, keyIdempotency: confKey})
	w.tasks[taskReady2] = w.createA(map[string]any{keyCommand: confReady})
	streamed := w.streamCreateTask(w.producerA, &producerv1.CreateTask{Seq: 1, Command: confReady, Payload: []byte(`{"secret":"` + confSecret + `"}`), IdempotencyKey: confStreamKey})
	if !streamed.GetOk() || streamed.GetTaskId() == "" {
		t.Fatalf("create on the stream as tenant A: %v", streamed)
	}
	w.tasks[taskStreamed] = streamed.GetTaskId()
	w.tasks[taskDelayed] = w.createA(map[string]any{keyCommand: confDelayed, keyDelay: 3600, keyDedupe: confDedupe})
	w.tasks[taskClaimed] = w.createA(map[string]any{keyCommand: confClaimed})
	w.claimA(confClaimed, w.tasks[taskClaimed])
	refuses := newEventReceiver(t, http.StatusServiceUnavailable).url + "/?key=" + confSecret
	w.tasks[taskDead] = w.createA(map[string]any{keyCommand: confDead, "maxAttempts": 1, keyTaskID: confTaskID, keyWebhook: refuses})
	w.claimA(confDead, w.tasks[taskDead])
	dead := w.call(http.MethodPost, pathTasks+"/"+w.tasks[taskDead]+"/nack", w.workerA, map[string]any{keyDelay: 0, "reason": "boom"})
	w.expect(dead, http.StatusOK, "", "dead-letter")
	w.tasks[taskDone] = w.createA(map[string]any{keyCommand: confDone, keyWebhook: refuses})
	w.claimA(confDone, w.tasks[taskDone])
	w.finishA(w.tasks[taskDone])
	// With a concurrency key the idempotency key and the deduplication key from
	// above name other tasks.
	w.tasks[taskKeyed] = w.createA(map[string]any{keyCommand: confKeyed, keyConcurrencyKey: confConcurrency, keyIdempotency: confKey})
	w.claimA(confKeyed, w.tasks[taskKeyed])
	w.tasks[taskParked] = w.createA(map[string]any{keyCommand: confKeyed, keyConcurrencyKey: confConcurrency, keyDedupe: confDedupe})
	parked := w.call(http.MethodPost, pathClaim, w.workerA, map[string]any{keyCommands: []string{confKeyed}})
	w.expect(parked, http.StatusNoContent, "", "claim while the concurrency key is taken")
	for _, state := range []string{taskDead, taskDone} {
		w.callbacks["callback of the "+state+" task"] = w.givenUp(w.adminA, w.tasks[state])
	}

	for _, name := range []string{confTopic, confOtherTopic} {
		w.expect(w.call(http.MethodPut, topicPath(name), w.adminA, topicBody(20)), http.StatusCreated, "", "topic of tenant A")
	}
	subscribed := w.call(http.MethodPut, subscriptionPath(confTopic, confSubscription), w.adminA, topicBody(20))
	w.expect(subscribed, http.StatusCreated, "", "subscription of tenant A")
	published := w.call(http.MethodPost, publishPath(confTopic), w.producerA, map[string]any{
		keyPayload: map[string]any{"secret": confSecret}, keyMessageID: strings.TrimSuffix(confCopyID, ":"+confSubscription),
	})
	w.expect(published, http.StatusAccepted, "", "publish as tenant A")
	w.tasks[taskCopy] = confCopyID
	late := w.call(http.MethodPut, subscriptionPath(confTopic, confOtherSubscription), w.adminA, topicBody(20))
	w.expect(late, http.StatusCreated, "", "second subscription of tenant A")
	for _, name := range []string{confSchedule, confOtherSchedule} {
		w.expect(w.call(http.MethodPut, schedulePath(name), w.adminA, scheduleBody("of-tenant-a")), http.StatusCreated, "", "schedule of tenant A")
	}

	w.baseline = w.snapshot()
	for name, view := range w.baseline {
		if !strings.HasPrefix(view, "20") {
			t.Fatalf("tenant A cannot read its own %s: %s", name, view)
		}
	}
	for replay, state := range map[string]string{
		replayOfKey: taskReady, replayOfStreamKey: taskStreamed, replayOfDedupe: taskDelayed,
		replayOfKeyedKey: taskKeyed, replayOfKeyedDedupe: taskParked,
	} {
		if !strings.Contains(w.baseline[replay], `"id":"`+w.tasks[state]+`"`) {
			t.Fatalf("tenant A's %s: %s; want its %s task %s", replay, w.baseline[replay], state, w.tasks[state])
		}
	}
	return w
}

// seedTaskFinishedLongAgo writes, into the data directory the server is about
// to open, a task of tenant that finished with status so long ago that its
// retention is over (moveEndBack). It returns the task ID.
func seedTaskFinishedLongAgo(t *testing.T, cfg *config.Config, command, tenant string, status domain.TaskStatus) string {
	t.Helper()
	const worker = "a-worker-of-long-ago"
	ctx := context.Background()
	var id string
	suiteData(t, cfg, func(db *pebblestore.DB, repo *pebblestore.TaskRepository) {
		task, err := repo.Enqueue(ctx, domain.Command(command), `{"secret":"`+confSecret+`"}`, 0, "", 3, "", "", "", time.Time{}, tenant)
		if err != nil {
			t.Fatalf("seed the task: %v", err)
		}
		if _, held, err := repo.Claim(ctx, worker, []domain.Command{task.Command}, 60, 50, 3, tenant); err != nil || !held {
			t.Fatalf("claim the seeded task: %v, %v", held, err)
		}
		if _, err := pebblestore.NewResultRepository(db, time.UTC).Finish(ctx, coretask.Submission{
			WorkerID: worker, TenantID: tenant, Result: domain.ResultRecord{TaskID: task.ID, Status: status, CompletedAt: time.Now()},
		}); err != nil {
			t.Fatalf("finish the seeded task: %v", err)
		}
		moveEndBack(t, db, task.ID)
		id = task.ID
	})
	return id
}

// moveEndBack moves the end of the finished task id a year back, in its body
// and in the finished index. That is longer than a queue keeps a task by
// default, and no test can wait for a retention.
func moveEndBack(t *testing.T, db *pebblestore.DB, id string) {
	t.Helper()
	body, err := db.Get(pebblestore.KeyTask(id))
	if err != nil {
		t.Fatalf("read the finished task: %v", err)
	}
	var task domain.Task
	if err := json.Unmarshal(body, &task); err != nil || task.FinishedAt == nil {
		t.Fatalf("the finished task is %s: %v", body, err)
	}
	entry := pebblestore.KeyDone(task.Command, task.TenantID, uint64(task.FinishedAt.Unix()), id)
	longAgo := task.FinishedAt.AddDate(-1, 0, 0)
	task.FinishedAt = &longAgo
	if body, err = json.Marshal(task); err != nil {
		t.Fatalf("encode the finished task: %v", err)
	}
	if err := errors.Join(
		db.Delete(entry),
		db.Set(pebblestore.KeyDone(task.Command, task.TenantID, uint64(longAgo.Unix()), id), []byte(task.Status)),
		db.Set(pebblestore.KeyTask(id), body),
	); err != nil {
		t.Fatalf("move the end of the finished task back: %v", err)
	}
}

func topicBody(maxConsumers int) map[string]any {
	return map[string]any{"priorityTiers": []int{0, 3}, "maxAttempts": 5, "deadLetterTopicRef": "conf-dlq", "retentionSeconds": 3600, "maxConsumers": maxConsumers}
}

// scheduleBody is a schedule whose only slot is years away, so it never
// fires while the suite runs.
func scheduleBody(owner string) map[string]any {
	return map[string]any{"cron": "0 0 29 2 *", keyCommand: "conf-scheduled", keyPayload: map[string]any{"owner": owner}}
}

// createA creates a task of tenant A and returns its ID.
func (w *isolationWorld) createA(body map[string]any) string {
	w.t.Helper()
	body[keyPayload] = map[string]any{"secret": confSecret}
	r := w.call(http.MethodPost, pathTasks, w.producerA, body)
	w.expect(r, http.StatusAccepted, "", "create as tenant A")
	id, _ := r.body[keyID].(string)
	if id == "" {
		w.t.Fatalf("create as tenant A returned no id: %s", r.raw)
	}
	return id
}

// call sends a request. Tenant B's worker names itself after tenant A's.
func (w *isolationWorld) call(method, path, token string, body any) apiResult {
	w.t.Helper()
	if token == w.workerB {
		return w.callWith(method, path, token, body, middleware.HeaderWorkerID, confWorkerID)
	}
	return w.callWith(method, path, token, body)
}

// claimA leases the task id of command to tenant A's worker for long enough
// that the lease outlives the suite.
func (w *isolationWorld) claimA(command, id string) {
	w.t.Helper()
	r := w.call(http.MethodPost, pathClaim, w.workerA, map[string]any{keyCommands: []string{command}, "leaseSeconds": 3600})
	w.expect(r, http.StatusOK, "", "claim as tenant A")
	if r.body[keyID] != id || r.body["workerId"] != confWorkerID {
		w.t.Fatalf("tenant A claimed %s, want task %s leased to %s", r.raw, id, confWorkerID)
	}
}

// finishA completes the task id, which tenant A's worker holds.
func (w *isolationWorld) finishA(id string) {
	w.t.Helper()
	r := w.call(http.MethodPost, pathTasks+"/"+id+"/result", w.workerA, map[string]any{keyStatus: statusCompleted, keyResult: map[string]any{"secret": confSecret}})
	w.expect(r, http.StatusOK, "", "finish as tenant A")
}

// givenUp waits until the callback of the task id has been given up and returns its
// ID. token is the one of an administrator.
func (s *bindingSuite) givenUp(token, id string) string {
	s.t.Helper()
	var event string
	wait.Until(s.t, wakeupTimeout, "the callback of "+id+" to be given up", func() bool {
		r := s.call(http.MethodGet, pathCallbacks+"?state=failed", token, nil)
		listed, _ := r.body["callbacks"].([]any)
		for _, one := range listed {
			if of, _ := one.(map[string]any); of[keyTaskID] == id {
				event, _ = of[keyID].(string)
			}
		}
		return event != ""
	})
	return event
}

// Names of what a snapshot holds besides the objects themselves.
const (
	keyTrail            = "audit trail"
	replayOfKey         = "create with its idempotency key"
	replayOfStreamKey   = "create with the idempotency key it used on the stream"
	replayOfDedupe      = "create with its deduplication key"
	replayOfKeyedKey    = "create with its concurrency key and its idempotency key"
	replayOfKeyedDedupe = "create with its concurrency key and its deduplication key"
)

// snapshot reads every object of tenant A as tenant A. It also repeats the
// creates tenant A made under its keys: while a key still names its task
// the create answers with that task and writes nothing.
func (w *isolationWorld) snapshot() map[string]string {
	w.t.Helper()
	read := func(path string) string {
		r := w.call(http.MethodGet, path, w.adminA, nil)
		return strconv.Itoa(r.status) + " " + r.raw
	}
	replay := func(body map[string]any) string {
		body[keyPayload] = map[string]any{"secret": confSecret}
		r := w.call(http.MethodPost, pathTasks, w.producerA, body)
		return strconv.Itoa(r.status) + " " + r.raw
	}
	view := map[string]string{
		"result of the finished task": read(pathTasks + "/" + w.tasks[taskDone] + "/result"),
		"topic":                       read(pathAdmin + "/topics/" + confTopic),
		"topic list":                  read(pathAdmin + "/topics"),
		"subscription":                read(subscriptionPath(confTopic, confSubscription)),
		"subscriptions of its topic":  read(topicPath(confTopic) + "/subscriptions"),
		"schedule":                    read(pathAdmin + "/schedules/" + confSchedule),
		"schedule list":               read(pathAdmin + "/schedules"),
		"queue list":                  read(pathAdminQueues),
		keyTrail:                      read(pathAudit),
		"callbacks":                   read(pathCallbacks + "?state=failed"),
		replayOfKey:                   replay(map[string]any{keyCommand: confReady, keyIdempotency: confKey}),
		replayOfStreamKey:             replay(map[string]any{keyCommand: confReady, keyIdempotency: confStreamKey}),
		replayOfDedupe:                replay(map[string]any{keyCommand: confDelayed, keyDelay: 3600, keyDedupe: confDedupe}),
		replayOfKeyedKey:              replay(map[string]any{keyCommand: confKeyed, keyConcurrencyKey: confConcurrency, keyIdempotency: confKey}),
		replayOfKeyedDedupe:           replay(map[string]any{keyCommand: confKeyed, keyConcurrencyKey: confConcurrency, keyDedupe: confDedupe}),
	}
	for state, id := range w.tasks {
		view[state+" task"] = read(pathTasks + "/" + id)
	}
	for _, command := range confCommands {
		view["counters of "+command] = read(pathAdminQueues + "/" + command)
	}
	for command, state := range confListings {
		view["listing of "+command] = read(pathAdminQueues + "/" + command + "/tasks?state=" + state)
	}
	return view
}

// expectUnchanged fails when tenant A, reading its objects again, sees
// anything other than what it saw before tenant B acted.
func (w *isolationWorld) expectUnchanged() {
	w.t.Helper()
	now := w.snapshot()
	for _, name := range slices.Sorted(maps.Keys(w.baseline)) {
		if now[name] != w.baseline[name] {
			w.t.Errorf("tenant A's %s changed:\n before %s\n after  %s", name, w.baseline[name], now[name])
		}
	}
}

// objectCall is one call about an object: the path and the body for an ID.
type objectCall struct {
	method string
	path   func(id string) string
	body   func(id string) any
}

func post(path func(id string) string, body any) objectCall {
	return objectCall{method: http.MethodPost, path: path, body: func(string) any { return body }}
}

func taskPath(suffix string) func(id string) string {
	return func(id string) string { return pathTasks + "/" + id + suffix }
}

// expectAsMissing makes call as tenant B, with token, once for each of
// tenant A's objects and once for an object that does not exist, and
// requires the same status and body for both. A 403 passes like any other
// answer: when the object that does not exist gets it too. An answer may
// repeat the ID it was asked about, so IDs are compared as placeholders.
func (w *isolationWorld) expectAsMissing(token string, call objectCall, objects map[string]string, missingID string) {
	w.t.Helper()
	body := func(id string) any {
		if call.body == nil {
			return nil
		}
		return call.body(id)
	}
	missing := w.call(call.method, call.path(missingID), token, body(missingID))
	want := strings.ReplaceAll(missing.raw, missingID, "<id>")
	if missing.status >= 200 && missing.status < 300 && call.method != http.MethodDelete && !strings.Contains(want, "error") {
		w.t.Fatalf("%s %s for an object that does not exist succeeded: %d %s", call.method, call.path("<id>"), missing.status, missing.raw)
	}
	for _, name := range slices.Sorted(maps.Keys(objects)) {
		id := objects[name]
		got := w.call(call.method, call.path(id), token, body(id))
		if got.status != missing.status || strings.ReplaceAll(got.raw, id, "<id>") != want {
			w.t.Errorf("%s %s for tenant A's %s: %d %s; want the answer for an object that does not exist: %d %s",
				call.method, call.path("<id>"), name, got.status, got.raw, missing.status, missing.raw)
		}
	}
}

// expectOwn requires that a create by tenant B that reused something tenant
// A chose made a task of tenant B, and returns its ID.
func (w *isolationWorld) expectOwn(task map[string]any, foreignID, label string) string {
	w.t.Helper()
	id, _ := task[keyID].(string)
	if id == "" || id == foreignID || task[keyTenantID] != isoTenantB {
		w.t.Fatalf("%s: got %v; want a new task of tenant B, not %s", label, task, foreignID)
	}
	return id
}

// forget deletes tasks tenant B created, so that what tenant B is told about
// a command afterwards is again what it is told about an unused one.
func (w *isolationWorld) forget(ids ...string) {
	w.t.Helper()
	for _, id := range ids {
		if r := w.call(http.MethodDelete, pathAdmin+"/tasks/"+id, w.adminB, nil); r.status != http.StatusNoContent {
			w.t.Fatalf("delete tenant B's task %s: %d %s", id, r.status, r.raw)
		}
	}
}

// ownTask creates a ready task of tenant B under command and returns its ID.
func (w *isolationWorld) ownTask(command string) string {
	w.t.Helper()
	r := w.call(http.MethodPost, pathTasks, w.producerB, map[string]any{keyCommand: command, keyPayload: 1})
	w.expect(r, http.StatusAccepted, "", "create as tenant B")
	id, _ := r.body[keyID].(string)
	return id
}

// isolationCase is what the suite does for one route.
type isolationCase struct {
	// exempt, when set, says why the route carries no tenant data. The
	// suite still requires that its answer names nothing of tenant A.
	exempt string
	// run calls the route as tenant B against tenant A's objects.
	run func(w *isolationWorld)
}

// isolationCases is the table of ADR 0018 rule 8: one entry per registered
// route, keyed by method and route pattern.
func isolationCases() map[string]isolationCase {
	lease := func(action string, body map[string]any) isolationCase {
		return isolationCase{run: func(w *isolationWorld) {
			w.expectAsMissing(w.workerB, post(taskPath("/"+action), body), w.tasks, uuid.NewString())
		}}
	}
	adminTask := func(method, suffix string) isolationCase {
		return isolationCase{run: func(w *isolationWorld) {
			path := func(id string) string { return pathAdmin + "/tasks/" + id + suffix }
			w.expectAsMissing(w.adminB, objectCall{method: method, path: path}, w.tasks, uuid.NewString())
		}}
	}
	// What only the operator of the installation may do says nothing to the
	// administrator of a tenant.
	operator := func(method, path string) isolationCase {
		return isolationCase{run: func(w *isolationWorld) {
			if r := w.call(method, pathAdmin+path, w.adminB, map[string]any{}); r.status != http.StatusForbidden {
				w.t.Errorf("%s %s for an administrator: %d %s", method, path, r.status, r.raw)
			}
		}}
	}
	// The console is one page with its files, the same for everybody, also for somebody
	// without a token. What it shows comes through the API.
	console := func(method string, paths ...string) isolationCase {
		return isolationCase{run: func(w *isolationWorld) {
			for _, path := range paths {
				theirs, nobodys := w.call(method, path, w.adminB, nil), w.call(method, path, "", nil)
				if theirs.status != http.StatusOK || nobodys.status != http.StatusOK || theirs.raw != nobodys.raw {
					w.t.Errorf("%s %s = %d for tenant B and %d without a token, want the same answer", method, path, theirs.status, nobodys.status)
				}
				w.expectNothingOfA(method+" "+path, theirs.raw)
			}
		}}
	}
	return map[string]isolationCase{
		"GET /console":        console(http.MethodGet, "/console"),
		"HEAD /console":       console(http.MethodHead, "/console"),
		"GET /console/*path":  console(http.MethodGet, "/console/", "/console/queues?name="+confReady, "/console/static/x/console.js"),
		"HEAD /console/*path": console(http.MethodHead, "/console/", "/console/static/x/console.js"),

		"GET /metrics":              {exempt: "metrics for the operator's scraper: totals across tenants and no task data. Only an operator who sets metrics.tenantLabel gets the tenants by name"},
		"GET /livez":                {exempt: "liveness probe: says that the process serves HTTP and nothing else"},
		"GET /readyz":               {exempt: "readiness probe: the storage and Raft checks of this node, no tenant data"},
		"GET /healthz":              {exempt: "the readiness probe under its older name"},
		"GET /readyz/raft":          {exempt: "quorum check of this node: no tenant data"},
		"GET /version":              {exempt: "build of the running binary: no tenant data"},
		"GET /v1/codeq/raft/status": {exempt: "Raft leadership of this node per shard: no tenant data"},
		"GET /v1/codeq/whoami":      {run: (*isolationWorld).whoAmICase},

		"POST /v1/codeq/tasks":                     {run: (*isolationWorld).createCase},
		"POST /v1/codeq/tasks/batch":               {run: (*isolationWorld).batchCreateCase},
		"POST /v1/codeq/topics/:topicName/publish": {run: (*isolationWorld).publishCase},
		"POST /v1/codeq/tasks/:id/cancel":          {run: (*isolationWorld).cancelCase},
		"POST /v1/codeq/tasks/claim":               {run: (*isolationWorld).claimCase},
		"POST /v1/codeq/tasks/claim/batch":         {run: (*isolationWorld).batchClaimCase},

		"POST /v1/codeq/tasks/:id/heartbeat": lease("heartbeat", map[string]any{"extendSeconds": 7200}),
		"POST /v1/codeq/tasks/:id/progress":  lease("progress", map[string]any{"progress": map[string]any{"by": isoTenantB}}),
		"POST /v1/codeq/tasks/:id/abandon":   lease("abandon", map[string]any{}),
		"POST /v1/codeq/tasks/:id/nack":      lease("nack", map[string]any{keyDelay: 0, "reason": "by tenant B"}),
		"POST /v1/codeq/tasks/:id/defer":     lease("defer", map[string]any{keyDelay: 0, "reason": "by tenant B"}),
		"POST /v1/codeq/tasks/:id/result":    lease("result", map[string]any{keyStatus: statusCompleted, keyResult: map[string]any{"by": isoTenantB}}),
		"POST /v1/codeq/tasks/batch/results": {run: (*isolationWorld).batchResultsCase},

		"GET /v1/codeq/tasks/:id":        {run: (*isolationWorld).readTaskCase},
		"GET /v1/codeq/tasks/:id/result": {run: (*isolationWorld).readResultCase},

		"GET /v1/codeq/admin/topics":               {run: (*isolationWorld).listTopicsCase},
		"PUT /v1/codeq/admin/topics/:topicName":    {run: (*isolationWorld).putTopicCase},
		"GET /v1/codeq/admin/topics/:topicName":    {run: (*isolationWorld).readTopicCase},
		"DELETE /v1/codeq/admin/topics/:topicName": {run: (*isolationWorld).deleteTopicCase},

		"GET /v1/codeq/admin/topics/:topicName/subscriptions":          {run: (*isolationWorld).listSubscriptionsCase},
		"PUT /v1/codeq/admin/topics/:topicName/subscriptions/:name":    {run: (*isolationWorld).putSubscriptionCase},
		"GET /v1/codeq/admin/topics/:topicName/subscriptions/:name":    {run: (*isolationWorld).readSubscriptionCase},
		"DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name": {run: (*isolationWorld).deleteSubscriptionCase},

		"PUT /v1/codeq/admin/schedules/:name":      {run: (*isolationWorld).putScheduleCase},
		"GET /v1/codeq/admin/schedules/:name":      {run: (*isolationWorld).readScheduleCase},
		"GET /v1/codeq/admin/schedules":            {run: (*isolationWorld).listSchedulesCase},
		"DELETE /v1/codeq/admin/schedules/:name":   {run: (*isolationWorld).deleteScheduleCase},
		"POST /v1/codeq/admin/schedules/:name/run": {run: (*isolationWorld).runScheduleCase},

		"GET /v1/codeq/admin/queues":                       {run: (*isolationWorld).queueListCase},
		"GET /v1/codeq/admin/queues/:command":              {run: (*isolationWorld).queueCountersCase},
		"GET /v1/codeq/admin/queues/:command/tasks":        {run: (*isolationWorld).queueListingCase},
		"POST /v1/codeq/admin/queues/:command/pause":       {run: (*isolationWorld).pauseQueueCase},
		"POST /v1/codeq/admin/queues/:command/resume":      {run: (*isolationWorld).resumeQueueCase},
		"POST /v1/codeq/admin/queues/:command/purge":       {run: (*isolationWorld).purgeQueueCase},
		"POST /v1/codeq/admin/queues/:command/dlq/requeue": {run: (*isolationWorld).requeueQueueCase},
		"POST /v1/codeq/admin/tasks/:id/requeue":           adminTask(http.MethodPost, "/requeue"),
		"DELETE /v1/codeq/admin/tasks/:id":                 adminTask(http.MethodDelete, ""),
		"POST /v1/codeq/admin/tasks/cleanup":               {run: (*isolationWorld).cleanupCase},
		"GET /v1/codeq/admin/audit":                        {run: (*isolationWorld).auditCase},
		"GET /v1/codeq/admin/callbacks":                    {run: (*isolationWorld).callbackListingCase},
		"POST /v1/codeq/admin/callbacks/:id/redeliver":     {run: (*isolationWorld).redeliverCase},

		"GET /v1/codeq/admin/cluster/members":             operator(http.MethodGet, "/cluster/members"),
		"POST /v1/codeq/admin/cluster/members":            operator(http.MethodPost, "/cluster/members"),
		"DELETE /v1/codeq/admin/cluster/members/:id":      operator(http.MethodDelete, "/cluster/members/node-1"),
		"POST /v1/codeq/admin/cluster/transfer":           operator(http.MethodPost, "/cluster/transfer"),
		"GET /v1/codeq/admin/cluster/node":                operator(http.MethodGet, "/cluster/node"),
		"POST /v1/codeq/admin/cluster/node/welcome":       operator(http.MethodPost, "/cluster/node/welcome"),
		"POST /v1/codeq/admin/cluster/node/groups/:group": operator(http.MethodPost, "/cluster/node/groups/0"),
		"POST /v1/codeq/admin/cluster/node/transferred":   operator(http.MethodPost, "/cluster/node/transferred"),
		takesBackup: operator(http.MethodPost, "/cluster/backup"),
	}
}

// uncoveredRoutes compares the registered routes with the table. missing are
// routes without a case; stale are cases whose route is not registered.
func uncoveredRoutes(routes gin.RoutesInfo, cases map[string]isolationCase) (missing, stale []string) {
	registered := make(map[string]bool, len(routes))
	for _, route := range routes {
		key := route.Method + " " + route.Path
		registered[key] = true
		if _, ok := cases[key]; !ok {
			missing = append(missing, key)
		}
	}
	for key := range cases {
		if !registered[key] {
			stale = append(stale, key)
		}
	}
	slices.Sort(missing)
	slices.Sort(stale)
	return missing, stale
}

// runCase runs one case as a subtest and then requires that tenant A's
// objects are as they were.
func (w *isolationWorld) runCase(name string, run func(*isolationWorld)) {
	w.root.Run(name, func(t *testing.T) {
		w.t = t
		defer func() { w.t = w.root }()
		run(w)
		w.expectUnchanged()
	})
}

func TestTenantIsolationConformance(t *testing.T) {
	t.Parallel()
	w := newIsolationWorld(t)
	cases := isolationCases()

	missing, stale := uncoveredRoutes(w.engine.Routes(), cases)
	for _, route := range missing {
		t.Errorf("route %s has no tenant-isolation case: add it to isolationCases with what another tenant gets from it (ADR 0018 rule 8)", route)
	}
	for _, route := range stale {
		t.Errorf("isolationCases names %s, which is not a registered route: remove the case or fix its key", route)
	}
	for _, route := range w.engine.Routes() {
		key := route.Method + " " + route.Path
		c, ok := cases[key]
		switch {
		case !ok:
		case (c.exempt == "") == (c.run == nil):
			t.Errorf("%s must have either a case or a reason to be exempt", key)
		case c.exempt == "":
			w.runCase(key, c.run)
		case route.Method != http.MethodGet || strings.Contains(route.Path, ":"):
			t.Errorf("%s is exempt, and the suite can only call an exempt GET without parameters: write its case", key)
		default:
			w.runCase(key, func(w *isolationWorld) { w.exemptCase(route.Path) })
		}
	}

	messages := streamCases()
	for _, problem := range uncoveredStreamMessages(messages) {
		t.Errorf("stream message %s has no tenant-isolation case: add it to streamCases (ADR 0018 rule 8)", problem)
	}
	for _, key := range slices.Sorted(maps.Keys(messages)) {
		w.runCase("stream "+key, messages[key])
	}

	// A token is a worker's by its scopes alone too (ADR 0030). Such a worker of
	// tenant B has no list that holds it to some commands, and it gets as little
	// of tenant A: every case with a worker in it runs again with a token that
	// names the worker scopes and has no eventTypes, for each of the audiences.
	for from, audience := range audiences {
		w.workerB = w.scopedToken(isoTenantB, strings.Fields(isoWorkerScopes), nil, audience)
		for _, key := range slices.Sorted(maps.Keys(cases)) {
			if withAWorker(key) {
				w.runCase(key+", a worker without eventTypes and with "+from, cases[key].run)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(messages)) {
			if strings.HasPrefix(key, "worker.") {
				w.runCase("stream "+key+", a worker without eventTypes and with "+from, messages[key])
			}
		}
	}
}

// withAWorker reports whether the case of a route has the worker of tenant B in
// it: the worker routes, and the ones that a worker may read.
func withAWorker(row string) bool {
	switch row {
	case "GET /v1/codeq/tasks/:id", "GET /v1/codeq/tasks/:id/result", whoAmIRow:
		return true
	}
	return len(routeScopes[row]) > 0 && !strings.Contains(row, adminPrefix)
}

// TestConformanceTablesRejectWhatHasNoCase holds the suite to its own rule:
// a route or a stream message nobody wrote a case for, and a case that names
// neither, are reported.
func TestConformanceTablesRejectWhatHasNoCase(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	noop := func(*gin.Context) {}
	engine.GET("/v1/codeq/tasks/:id", noop)
	engine.POST("/v1/codeq/admin/queues/:command/rename", noop)
	engine.GET("/v1/codeq/admin/tenants", noop)

	missing, stale := uncoveredRoutes(engine.Routes(), isolationCases())
	want := []string{"GET /v1/codeq/admin/tenants", "POST /v1/codeq/admin/queues/:command/rename"}
	if !slices.Equal(missing, want) {
		t.Fatalf("routes without a case: %v, want %v", missing, want)
	}
	if len(stale) != len(isolationCases())-1 {
		t.Fatalf("%d cases reported as stale, want every case but the one registered (%d)", len(stale), len(isolationCases())-1)
	}

	messages := streamCases()
	delete(messages, "worker.nack")
	delete(messages, "producer.create_batch")
	messages["worker.resume"] = func(*isolationWorld) {}
	want = []string{"producer.create_batch", "worker.nack", "worker.resume (not a message of either stream)"}
	if got := uncoveredStreamMessages(messages); !slices.Equal(got, want) {
		t.Fatalf("stream messages without a case: %v, want %v", got, want)
	}
}

// exemptCase calls a route that is exempt from the table as tenant B and
// requires that its answer names nothing of tenant A: not the tenant, not a
// task and not a payload.
func (w *isolationWorld) exemptCase(path string) {
	w.expectNothingOfA("GET "+path, w.call(http.MethodGet, path, w.adminB, nil).raw)
}

func (w *isolationWorld) expectNothingOfA(request, answer string) {
	owned := []string{isoTenantA, confSecret, w.pastRetention}
	for _, id := range w.tasks {
		owned = append(owned, id)
	}
	for _, mark := range owned {
		if strings.Contains(answer, mark) {
			w.t.Errorf("%s should tell nothing about a tenant, and its answer names %q of tenant A", request, mark)
		}
	}
}

// ---------------------------------------------------------------- creates

// createCase: a key or a name tenant A chose means nothing to tenant B.
func (w *isolationWorld) createCase() {
	create := func(body map[string]any) apiResult {
		body[keyPayload] = map[string]any{"owner": isoTenantB}
		return w.call(http.MethodPost, pathTasks, w.producerB, body)
	}
	withKey := create(map[string]any{keyCommand: confReady, keyIdempotency: confKey})
	w.expect(withKey, http.StatusAccepted, "", "create with tenant A's idempotency key")
	withDedupe := create(map[string]any{keyCommand: confDelayed, keyDelay: 3600, keyDedupe: confDedupe})
	w.expect(withDedupe, http.StatusAccepted, "", "create with tenant A's deduplication key")
	keyed := create(map[string]any{keyCommand: confKeyed, keyConcurrencyKey: confConcurrency, keyIdempotency: confKey})
	w.expect(keyed, http.StatusAccepted, "", "create with tenant A's concurrency key and idempotency key")
	keyedDedupe := create(map[string]any{keyCommand: confKeyed, keyConcurrencyKey: confConcurrency, keyDedupe: confDedupe})
	w.expect(keyedDedupe, http.StatusAccepted, "", "create with tenant A's concurrency key and deduplication key")
	w.forget(
		w.expectOwn(withKey.body, w.tasks[taskReady], "create with tenant A's idempotency key"),
		w.expectOwn(withDedupe.body, w.tasks[taskDelayed], "create with tenant A's deduplication key"),
		w.expectOwn(keyed.body, w.tasks[taskKeyed], "create with tenant A's concurrency key and idempotency key"),
		w.expectOwn(keyedDedupe.body, w.tasks[taskParked], "create with tenant A's concurrency key and deduplication key"),
	)
	// A task ID is one namespace for every tenant, the documented exception
	// to rule 3 of ADR 0018: the answer is a 409 that carries no task.
	named := create(map[string]any{keyCommand: confDead, keyTaskID: confTaskID})
	taken, _ := json.Marshal(domain.ErrTaskIDConflict)
	if named.status != http.StatusConflict || named.raw != string(taken) {
		w.t.Fatalf("create with tenant A's task ID: %d %s; want 409 %s and nothing else", named.status, named.raw, codeTaskID)
	}
}

func (w *isolationWorld) batchCreateCase() {
	item := func(extra map[string]any) map[string]any {
		extra[keyPayload] = map[string]any{"owner": isoTenantB}
		return extra
	}
	r := w.call(http.MethodPost, pathTasksBatch, w.producerB, map[string]any{keyTasks: []any{
		item(map[string]any{keyCommand: confReady, keyIdempotency: confKey}),
		item(map[string]any{keyCommand: confDelayed, keyDelay: 3600, keyDedupe: confDedupe}),
		item(map[string]any{keyCommand: confDead, keyTaskID: confTaskID}),
		item(map[string]any{keyCommand: confKeyed, keyConcurrencyKey: confConcurrency, keyIdempotency: confKey}),
		item(map[string]any{keyCommand: confKeyed, keyConcurrencyKey: confConcurrency, keyDedupe: confDedupe}),
	}})
	w.expect(r, http.StatusOK, "", "batch create")
	results, _ := r.body[keyResults].([]any)
	if len(results) != 5 {
		w.t.Fatalf("batch create: %s", r.raw)
	}
	at := func(i int) map[string]any { item, _ := results[i].(map[string]any); return item }
	task := func(i int) map[string]any { task, _ := at(i)[keyTask].(map[string]any); return task }
	w.forget(
		w.expectOwn(task(0), w.tasks[taskReady], "batch item with tenant A's idempotency key"),
		w.expectOwn(task(1), w.tasks[taskDelayed], "batch item with tenant A's deduplication key"),
		w.expectOwn(task(3), w.tasks[taskKeyed], "batch item with tenant A's concurrency key and idempotency key"),
		w.expectOwn(task(4), w.tasks[taskParked], "batch item with tenant A's concurrency key and deduplication key"),
	)
	if at(2)["error"] != codeTaskID || at(2)[keyTask] != nil {
		w.t.Fatalf("batch item with tenant A's task ID: %v; want %s and no task", at(2), codeTaskID)
	}
}

// publishCase: tenant B cannot publish to a topic of tenant A. A topic of its own
// with that name gives the message to the subscriptions of tenant B alone.
func (w *isolationWorld) publishCase() {
	named := func(id string) map[string]any {
		return map[string]any{keyPayload: map[string]any{"owner": isoTenantB}, keyMessageID: id}
	}
	w.expectAsMissing(w.producerB, post(publishPath, named(confMessageID)), map[string]string{"topic": confTopic}, missingName())
	w.withTopicOfB(func() {
		alone := w.call(http.MethodPost, publishPath(confTopic), w.producerB, named(confMessageID))
		if tasks, _ := alone.body[keyTasks].([]any); alone.status != http.StatusAccepted || tasks == nil || len(tasks) > 0 {
			w.t.Fatalf("publish while only tenant A has a subscription: %d %s", alone.status, alone.raw)
		}
		own := subscriptionPath(confTopic, confSubscription)
		w.expect(w.call(http.MethodPut, own, w.adminB, topicBody(7)), http.StatusCreated, "", "subscription of tenant B")
		w.expect(w.call(http.MethodPost, publishPath(confTopic), w.producerB, named(confMessageID)), http.StatusAccepted, "", "publish as tenant B")
		id := confMessageID + ":" + confSubscription
		copied := w.call(http.MethodGet, pathTasks+"/"+id, w.producerB, nil)
		if copied.status != http.StatusOK || copied.body[keyTenantID] != isoTenantB || copied.body[keyCommand] != confSubscribed {
			w.t.Fatalf("the copy of tenant B: %d %s", copied.status, copied.raw)
		}
		w.forget(id)

		// A task ID is one namespace for every tenant, and so is the ID of a
		// copy. The answer names no task.
		taken := w.call(http.MethodPost, publishPath(confTopic), w.producerB, named(strings.TrimSuffix(confCopyID, ":"+confSubscription)))
		if taken.status != http.StatusConflict || taken.body["error"] != codeTaskID || taken.body[keyTasks] != nil {
			w.t.Fatalf("publish with tenant A's message ID: %d %s; want 409 %s", taken.status, taken.raw, codeTaskID)
		}
		w.expect(w.call(http.MethodDelete, own+"?deletionPolicy=Delete", w.adminB, nil), http.StatusNoContent, "", "delete tenant B's subscription")
	})
}

// ----------------------------------------------------------------- claims

// cancelCase: neither a producer of tenant B, nor its administrator, nor a token
// that may cancel every task of tenant B learns of a task of tenant A or ends it.
func (w *isolationWorld) cancelCase() {
	anyOfB := w.scopedToken(isoTenantB, []string{auth.ScopeTasksCancel}, []string{"*"})
	for _, token := range []string{w.producerB, w.adminB, anyOfB} {
		w.expectAsMissing(token, post(taskPath("/cancel"), map[string]any{"reason": "by tenant B"}), w.tasks, uuid.NewString())
	}
}

// claimCase: tenant B's worker, with tenant A's worker ID, asks for the
// commands tenant A has ready tasks in. It gets what it gets for a command
// nobody uses, and when it has a task of its own, that task.
func (w *isolationWorld) claimCase() {
	unused := w.call(http.MethodPost, pathClaim, w.workerB, map[string]any{keyCommands: []string{confUnused}})
	got := w.call(http.MethodPost, pathClaim, w.workerB, map[string]any{keyCommands: confCommands})
	if got.status != http.StatusNoContent || got.status != unused.status || got.raw != unused.raw {
		w.t.Fatalf("claim of tenant A's commands: %d %s; want the answer for an unused command: %d %s", got.status, got.raw, unused.status, unused.raw)
	}
	own := w.ownTask(confOwn)
	mixed := w.call(http.MethodPost, pathClaim, w.workerB, map[string]any{keyCommands: append(slices.Clone(confCommands), confOwn)})
	w.expect(mixed, http.StatusOK, "", "claim with a task of tenant B behind tenant A's")
	if w.expectOwn(mixed.body, "", "claim") != own || mixed.body[keyWorkerID] != confWorkerID {
		w.t.Fatalf("claimed %s, want tenant B's own task %s leased to %s", mixed.raw, own, confWorkerID)
	}
	w.expect(w.call(http.MethodPost, pathTasks+"/"+own+"/abandon", w.workerB, nil), http.StatusOK, "", "abandon tenant B's task")
	w.forget(own)

	// Tenant A's concurrency key is at its limit. The same key of tenant B is not.
	keyed := w.call(http.MethodPost, pathTasks, w.producerB, map[string]any{keyCommand: confKeyed, keyPayload: 1, keyConcurrencyKey: confConcurrency})
	w.expect(keyed, http.StatusAccepted, "", "create with the concurrency key of tenant A")
	got = w.call(http.MethodPost, pathClaim, w.workerB, map[string]any{keyCommands: []string{confKeyed}})
	w.expect(got, http.StatusOK, "", "claim with the concurrency key that tenant A has used up")
	w.releaseOwn(w.expectOwn(got.body, w.tasks[taskParked], "claim with the concurrency key of tenant A"))
}

func (w *isolationWorld) batchClaimCase() {
	unused := w.call(http.MethodPost, pathClaim+"/batch", w.workerB, map[string]any{keyCommands: []string{confUnused}, "count": 5})
	got := w.call(http.MethodPost, pathClaim+"/batch", w.workerB, map[string]any{keyCommands: confCommands, "count": 5})
	if got.status != http.StatusNoContent || got.status != unused.status || got.raw != unused.raw {
		w.t.Fatalf("batch claim of tenant A's commands: %d %s; want the answer for an unused command: %d %s", got.status, got.raw, unused.status, unused.raw)
	}
	own := w.ownTask(confOwn)
	mixed := w.call(http.MethodPost, pathClaim+"/batch", w.workerB, map[string]any{keyCommands: append(slices.Clone(confCommands), confOwn), "count": 5})
	w.expect(mixed, http.StatusOK, "", "batch claim with a task of tenant B behind tenant A's")
	claimed, _ := mixed.body[keyTasks].([]any)
	if len(claimed) != 1 {
		w.t.Fatalf("batch claim returned %s, want only tenant B's own task", mixed.raw)
	}
	only, _ := claimed[0].(map[string]any)
	if w.expectOwn(only, "", "batch claim") != own {
		w.t.Fatalf("batch claim returned %s, want tenant B's own task %s", mixed.raw, own)
	}
	w.expect(w.call(http.MethodPost, pathTasks+"/"+own+"/abandon", w.workerB, nil), http.StatusOK, "", "abandon tenant B's task")
	w.forget(own)
}

// batchResultsCase: every item that names a task of tenant A gets the
// per-item answer of an item that names no task.
func (w *isolationWorld) batchResultsCase() {
	ids, names := w.taskIDs()
	items := make([]any, len(ids))
	for i, id := range ids {
		items[i] = map[string]any{keyTaskID: id, keyStatus: statusCompleted, keyResult: map[string]any{"by": isoTenantB}}
	}
	r := w.call(http.MethodPost, pathTasks+"/batch/results", w.workerB, map[string]any{keyResults: items})
	w.expect(r, http.StatusOK, "", "batch results")
	results, _ := r.body[keyResults].([]any)
	if len(results) != len(ids) {
		w.t.Fatalf("batch results: %s", r.raw)
	}
	missing, _ := results[0].(map[string]any)
	if missing["error"] == nil || missing[keyResult] != nil {
		w.t.Fatalf("batch result for a task that does not exist: %v", missing)
	}
	for i := 1; i < len(results); i++ {
		got, _ := results[i].(map[string]any)
		if got["error"] != missing["error"] || got[keyResult] != nil || got[keyTaskID] != ids[i] {
			w.t.Errorf("batch result for tenant A's %s task: %v; want the answer of a task that does not exist: %v", names[i], got, missing)
		}
	}
}

// taskIDs returns a task ID that does not exist followed by the IDs of
// tenant A's tasks, with a name for each.
func (w *isolationWorld) taskIDs() (ids, names []string) {
	ids, names = []string{uuid.NewString()}, []string{"missing"}
	for _, name := range slices.Sorted(maps.Keys(w.tasks)) {
		ids = append(ids, w.tasks[name])
		names = append(names, name)
	}
	return ids, names
}

// ------------------------------------------------------------------ reads

// whoAmICase: each token of tenant B names tenant B, also the one of the worker
// that has the name of tenant A's worker, and the answer is all about the token.
func (w *isolationWorld) whoAmICase() {
	for name, token := range map[string]string{"producer": w.producerB, "worker": w.workerB, "administrator": w.adminB} {
		got := w.call(http.MethodGet, pathWhoAmI, token, nil)
		w.expect(got, http.StatusOK, "", name)
		if got.body[keyTenantID] != isoTenantB || strings.Contains(got.raw, isoTenantA) {
			w.t.Errorf("the %s of tenant B is told %s", name, got.raw)
		}
	}
}

func (w *isolationWorld) readTaskCase() {
	for _, token := range []string{w.producerB, w.workerB, w.adminB} {
		w.expectAsMissing(token, objectCall{method: http.MethodGet, path: taskPath("")}, w.tasks, uuid.NewString())
	}
}

// readResultCase: the result route answers for a task of another tenant as
// for a missing one, and at once also when asked to wait for the result:
// waiting would tell the caller that the task exists.
func (w *isolationWorld) readResultCase() {
	for _, token := range []string{w.producerB, w.workerB, w.adminB} {
		w.expectAsMissing(token, objectCall{method: http.MethodGet, path: taskPath("/result")}, w.tasks, uuid.NewString())
	}
	unfinished := map[string]string{taskReady: w.tasks[taskReady]}
	start := time.Now()
	w.expectAsMissing(w.producerB, objectCall{method: http.MethodGet, path: taskPath("/result?waitSeconds=20")}, unfinished, uuid.NewString())
	if waited := time.Since(start); waited > 10*time.Second {
		w.t.Errorf("the result of tenant A's unfinished task, asked for with waitSeconds=20, took %s: the route waited for a task the caller may not see", waited)
	}
}

// ----------------------------------------------------------------- topics

// missingName is a topic or schedule name nobody uses.
func missingName() string { return "conf-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12] }

func topicPath(name string) string { return pathAdmin + "/topics/" + name }

// putTopicCase: a topic name is a name inside a tenant. Tenant B writing the
// name tenant A uses creates its own topic, as with a name nobody uses.
func (w *isolationWorld) putTopicCase() {
	unused := missingName()
	fresh := w.call(http.MethodPut, topicPath(unused), w.adminB, topicBody(7))
	got := w.call(http.MethodPut, topicPath(confTopic), w.adminB, topicBody(7))
	if got.status != http.StatusCreated || got.status != fresh.status || got.body[keyTenantID] != isoTenantB {
		w.t.Fatalf("PUT of tenant A's topic name: %d %s; want a topic of tenant B created, as for an unused name (%d)", got.status, got.raw, fresh.status)
	}
	for _, name := range []string{unused, confTopic} {
		if r := w.call(http.MethodDelete, topicPath(name)+"?deletionPolicy=Delete", w.adminB, nil); r.status != http.StatusNoContent {
			w.t.Fatalf("delete tenant B's topic %s: %d %s", name, r.status, r.raw)
		}
	}
}

func (w *isolationWorld) readTopicCase() {
	for _, token := range w.readersOfB() {
		w.expectAsMissing(token, objectCall{method: http.MethodGet, path: topicPath}, map[string]string{"topic": confTopic}, missingName())
	}
}

// readersOfB are the tokens with which tenant B may read topics.
func (w *isolationWorld) readersOfB() []string {
	return []string{w.adminB, w.scopedToken(isoTenantB, []string{auth.ScopeQueuesRead}, nil)}
}

func (w *isolationWorld) deleteTopicCase() {
	path := func(name string) string { return topicPath(name) + "?deletionPolicy=Delete" }
	w.expectAsMissing(w.adminB, objectCall{method: http.MethodDelete, path: path}, map[string]string{"topic": confTopic}, missingName())
}

func (w *isolationWorld) listTopicsCase() {
	listing := pathAdmin + "/topics"
	if got := w.sameAsTenantC(http.MethodGet, listing, nil); got.raw != `{"topics":[]}` {
		w.t.Fatalf("topic list of tenant B: %s", got.raw)
	}
	w.expectNoCursor(listing + "?")
}

func subscriptionPath(topic, name string) string {
	return topicPath(topic) + "/subscriptions/" + name
}

// withTopicOfB runs act while tenant B has a topic with the name of tenant A's.
func (w *isolationWorld) withTopicOfB(act func()) {
	w.t.Helper()
	w.expect(w.call(http.MethodPut, topicPath(confTopic), w.adminB, topicBody(7)), http.StatusCreated, "", "topic of tenant B")
	act()
	w.expect(w.call(http.MethodDelete, topicPath(confTopic)+"?deletionPolicy=Delete", w.adminB, nil), http.StatusNoContent, "", "delete tenant B's topic")
}

// putSubscriptionCase: tenant B cannot subscribe to a topic of tenant A, and what
// it subscribes to its own topic of that name is its own.
func (w *isolationWorld) putSubscriptionCase() {
	path := func(topic string) string { return subscriptionPath(topic, confSubscription) }
	put := objectCall{method: http.MethodPut, path: path, body: func(string) any { return topicBody(7) }}
	w.expectAsMissing(w.adminB, put, map[string]string{"topic": confTopic}, missingName())
	w.withTopicOfB(func() {
		got := w.call(http.MethodPut, path(confTopic), w.adminB, topicBody(7))
		if got.status != http.StatusCreated || got.body[keyTenantID] != isoTenantB {
			w.t.Fatalf("PUT of tenant A's subscription name: %d %s; want a subscription of tenant B created", got.status, got.raw)
		}
		w.expect(w.call(http.MethodDelete, path(confTopic)+"?deletionPolicy=Delete", w.adminB, nil), http.StatusNoContent, "", "delete tenant B's subscription")
	})
}

// listSubscriptionsCase: tenant B learns nothing about the subscriptions of tenant A,
// also when it has a topic of the same name, and a cursor from tenant A's listing is
// no cursor for it.
func (w *isolationWorld) listSubscriptionsCase() {
	path := func(topic string) string { return topicPath(topic) + "/subscriptions" }
	for _, token := range w.readersOfB() {
		w.expectAsMissing(token, objectCall{method: http.MethodGet, path: path}, map[string]string{"topic": confTopic}, missingName())
	}
	w.withTopicOfB(func() {
		if got := w.call(http.MethodGet, path(confTopic), w.adminB, nil); got.status != http.StatusOK || got.raw != `{"subscriptions":[]}` {
			w.t.Fatalf("subscriptions of tenant B's topic: %d %s", got.status, got.raw)
		}
		w.expectNoCursor(path(confTopic) + "?")
	})
	w.expectNoCursor(path(confTopic) + "?")
}

func (w *isolationWorld) readSubscriptionCase() {
	path := func(name string) string { return subscriptionPath(confTopic, name) }
	read := objectCall{method: http.MethodGet, path: path}
	for _, token := range w.readersOfB() {
		w.expectAsMissing(token, read, map[string]string{"subscription": confSubscription}, missingName())
		w.withTopicOfB(func() {
			w.expectAsMissing(token, read, map[string]string{"subscription": confSubscription}, missingName())
		})
	}
}

// deleteSubscriptionCase: the deletion with purge would take the task that waits
// in the queue of tenant A's subscription.
func (w *isolationWorld) deleteSubscriptionCase() {
	path := func(name string) string {
		return subscriptionPath(confTopic, name) + "?deletionPolicy=Delete&purge=true"
	}
	remove := objectCall{method: http.MethodDelete, path: path}
	w.expectAsMissing(w.adminB, remove, map[string]string{"subscription": confSubscription}, missingName())
	w.withTopicOfB(func() {
		w.expect(w.call(http.MethodPut, subscriptionPath(confTopic, confSubscription), w.adminB, topicBody(7)), http.StatusCreated, "", "subscription of tenant B")
		w.expect(w.call(http.MethodDelete, path(confSubscription), w.adminB, nil), http.StatusNoContent, "", "delete tenant B's subscription")
	})
}

// -------------------------------------------------------------- schedules

func schedulePath(name string) string { return pathAdmin + "/schedules/" + name }

func (w *isolationWorld) putScheduleCase() {
	unused := missingName()
	fresh := w.call(http.MethodPut, schedulePath(unused), w.adminB, scheduleBody("of-tenant-b"))
	got := w.call(http.MethodPut, schedulePath(confSchedule), w.adminB, scheduleBody("of-tenant-b"))
	if got.status != http.StatusCreated || got.status != fresh.status || got.body[keyTenantID] != isoTenantB {
		w.t.Fatalf("PUT of tenant A's schedule name: %d %s; want a schedule of tenant B created, as for an unused name (%d)", got.status, got.raw, fresh.status)
	}
	for _, name := range []string{unused, confSchedule} {
		if r := w.call(http.MethodDelete, schedulePath(name), w.adminB, nil); r.status != http.StatusNoContent {
			w.t.Fatalf("delete tenant B's schedule %s: %d %s", name, r.status, r.raw)
		}
	}
}

func (w *isolationWorld) readScheduleCase() {
	w.expectAsMissing(w.adminB, objectCall{method: http.MethodGet, path: schedulePath}, map[string]string{"schedule": confSchedule}, missingName())
}

func (w *isolationWorld) deleteScheduleCase() {
	w.expectAsMissing(w.adminB, objectCall{method: http.MethodDelete, path: schedulePath}, map[string]string{"schedule": confSchedule}, missingName())
}

// runScheduleCase: tenant B cannot run tenant A's schedule. Once it has one of
// the same name, a run follows that one and makes a task of tenant B.
func (w *isolationWorld) runScheduleCase() {
	path := func(name string) string { return schedulePath(name) + "/run" }
	w.expectAsMissing(w.adminB, post(path, nil), map[string]string{"schedule": confSchedule}, missingName())

	own := w.call(http.MethodPut, schedulePath(confSchedule), w.adminB, scheduleBody("of-tenant-b"))
	w.expect(own, http.StatusCreated, "", "schedule of tenant B")
	run := w.call(http.MethodPost, path(confSchedule), w.adminB, nil)
	w.expect(run, http.StatusAccepted, "", "run of tenant B's schedule")
	if payload, _ := run.body[keyPayload].(string); payload != `{"owner":"of-tenant-b"}` {
		w.t.Errorf("run of tenant B's schedule: %s; want the payload of its own", run.raw)
	}
	w.forget(w.expectOwn(run.body, "", "run of the name tenant A uses"))
	w.expect(w.call(http.MethodDelete, schedulePath(confSchedule), w.adminB, nil), http.StatusNoContent, "", "delete tenant B's schedule")
}

// sameAsTenantC requires that tenant B gets, from a route that lists, what a
// tenant that owns nothing gets.
func (w *isolationWorld) sameAsTenantC(method, path string, body any) apiResult {
	w.t.Helper()
	nothing := w.call(method, path, w.adminC, body)
	got := w.call(method, path, w.adminB, body)
	if got.status != http.StatusOK || got.status != nothing.status || got.raw != nothing.raw {
		w.t.Fatalf("%s %s as tenant B: %d %s; want what a tenant that owns nothing gets: %d %s", method, path, got.status, got.raw, nothing.status, nothing.raw)
	}
	return got
}

func (w *isolationWorld) listSchedulesCase() {
	listing := pathAdmin + "/schedules"
	for _, path := range []string{listing, listing + "?limit=1"} {
		if got := w.sameAsTenantC(http.MethodGet, path, nil); got.raw != `{"schedules":[]}` {
			w.t.Fatalf("%s of tenant B: %s", path, got.raw)
		}
	}
	w.expectNoCursor(listing + "?")
}

// ----------------------------------------------------------------- queues

// queueListCase: nothing of tenant A is in the lists of tenant B, and a cursor from
// tenant A's list is no cursor for it.
func (w *isolationWorld) queueListCase() {
	if got := w.sameAsTenantC(http.MethodGet, pathAdminQueues, nil); got.raw != noQueues {
		w.t.Fatalf("queue list of tenant B: %s", got.raw)
	}
	w.expectNoCursor(pathAdminQueues + "?allTenants=false")
}

// expectNoCursor requires that the cursor of tenant A's first page of a listing gets
// tenant B the answer to a cursor that nobody was given.
func (w *isolationWorld) expectNoCursor(listing string) {
	w.t.Helper()
	page := w.call(http.MethodGet, listing+"&limit=1", w.adminA, nil)
	cursor, _ := page.body["nextCursor"].(string)
	if page.status != http.StatusOK || cursor == "" {
		w.t.Fatalf("tenant A's first page of %s has no cursor: %d %s", listing, page.status, page.raw)
	}
	made := w.call(http.MethodGet, listing+"&cursor=bm90LWEtY3Vyc29y", w.adminB, nil)
	got := w.call(http.MethodGet, listing+"&cursor="+cursor, w.adminB, nil)
	if got.status != http.StatusBadRequest || got.status != made.status || got.raw != made.raw {
		w.t.Fatalf("tenant A's cursor of %s as tenant B: %d %s; want the answer for a cursor nobody was given: %d %s", listing, got.status, got.raw, made.status, made.raw)
	}
}

// expectAsUnused requires, for a route about a command, that tenant B gets
// for each command of tenant A the answer it gets for an unused command.
func (w *isolationWorld) expectAsUnused(method string, path func(command string) string) {
	w.t.Helper()
	unused := w.call(method, path(confUnused), w.adminB, nil)
	if unused.status != http.StatusOK {
		w.t.Fatalf("%s %s: %d %s", method, path(confUnused), unused.status, unused.raw)
	}
	for _, command := range confCommands {
		got := w.call(method, path(command), w.adminB, nil)
		if got.status != unused.status || strings.ReplaceAll(got.raw, command, "<command>") != strings.ReplaceAll(unused.raw, confUnused, "<command>") {
			w.t.Errorf("%s %s for tenant A's %s queue: %d %s; want the answer for an unused command: %d %s", method, path("<command>"), command, got.status, got.raw, unused.status, unused.raw)
		}
	}
}

func (w *isolationWorld) queueCountersCase() {
	w.expectAsUnused(http.MethodGet, func(command string) string { return pathAdminQueues + "/" + command })
}

// queueListingCase: every state of every command of tenant A lists nothing
// for tenant B, and a cursor from tenant A's listing is no cursor for it.
func (w *isolationWorld) queueListingCase() {
	for _, state := range append([]string{"ready", "delayed", "inProgress", "dlq"}, finishedListings...) {
		w.expectAsUnused(http.MethodGet, func(command string) string { return pathAdminQueues + "/" + command + "/tasks?state=" + state })
	}
	w.expectNoCursor(pathAdminQueues + "/" + confReady + "/tasks?state=ready")
}

func (w *isolationWorld) callbackListingCase() {
	for _, state := range []string{"pending", "failed"} {
		if got := w.sameAsTenantC(http.MethodGet, pathCallbacks+"?state="+state, nil); got.raw != `{"callbacks":[]}` {
			w.t.Fatalf("%s callbacks of tenant B: %s", state, got.raw)
		}
	}
	w.expectNoCursor(pathCallbacks + "?state=failed")
}

// redeliverCase: the ID of a callback, which its receiver knows, is worth nothing
// without a token of its tenant.
func (w *isolationWorld) redeliverCase() {
	path := func(id string) string { return pathCallbacks + "/" + id + "/redeliver" }
	w.expectAsMissing(w.adminB, post(path, nil), w.callbacks, "evt-0123456789abcdef-"+uuid.NewString())
}

// whilePaused runs act while tenant A holds the queues of all its commands
// paused, and requires that act changes nothing about these pauses.
func (w *isolationWorld) whilePaused(act func()) {
	w.t.Helper()
	each := func(action string) {
		for _, command := range confCommands {
			r := w.call(http.MethodPost, pathAdminQueues+"/"+command+"/"+action, w.adminA, map[string]any{keyReason: confSecret})
			w.expect(r, http.StatusOK, "", action+" as tenant A")
		}
	}
	view := func() string {
		all := []string{w.call(http.MethodGet, pathAudit, w.adminA, nil).raw}
		for _, command := range confCommands {
			all = append(all, w.call(http.MethodGet, pathAdminQueues+"/"+command, w.adminA, nil).raw)
		}
		return strings.Join(all, "\n")
	}
	each("pause")
	before := view()
	act()
	if after := view(); after != before || strings.Count(after, `"paused":true`) != len(confCommands) {
		w.t.Errorf("tenant A's paused queues changed:\n before %s\n after  %s", before, after)
	}
	each("resume")
	// What tenant A did is in its trail.
	w.baseline[keyTrail] = w.snapshot()[keyTrail]
}

// pauseQueueCase: a pause belongs to the queue of one tenant. Tenant B, who
// pauses the commands tenant A has paused, starts pauses of its own and learns
// nothing about the others. They stand when tenant A resumes its queues, and
// tenant A does not notice them.
func (w *isolationWorld) pauseQueueCase() {
	queue := func(command string) string { return pathAdminQueues + "/" + command }
	w.whilePaused(func() {
		w.expectAsUnused(http.MethodGet, queue)
		for _, command := range append([]string{confUnused}, confCommands...) {
			r := w.call(http.MethodPost, queue(command)+"/pause", w.adminB, map[string]any{keyReason: "by tenant B"})
			w.expect(r, http.StatusOK, "", "pause as tenant B")
			if by, _ := r.body["pausedBy"].(string); !strings.HasSuffix(by, isoTenantB) || r.body["pauseReason"] != "by tenant B" {
				w.t.Errorf("tenant B paused %s and got %s, want a pause of its own", command, r.raw)
			}
		}
	})
	w.expectUnchanged()
	for _, command := range append([]string{confUnused}, confCommands...) {
		if state := w.call(http.MethodGet, queue(command), w.adminB, nil); state.body["paused"] != true {
			w.t.Errorf("tenant B paused %s, tenant A resumed it, and tenant B sees %s", command, state.raw)
		}
		w.expect(w.call(http.MethodPost, queue(command)+"/resume", w.adminB, nil), http.StatusOK, "", "resume as tenant B")
	}
}

func (w *isolationWorld) resumeQueueCase() {
	w.whilePaused(func() {
		w.expectAsUnused(http.MethodPost, func(command string) string { return pathAdminQueues + "/" + command + "/resume" })
	})
}

func (w *isolationWorld) purgeQueueCase() {
	for _, state := range []string{"ready", "delayed", "dlq"} {
		w.expectAsUnused(http.MethodPost, func(command string) string {
			return pathAdminQueues + "/" + command + "/purge?limit=1000&state=" + state
		})
	}
}

func (w *isolationWorld) requeueQueueCase() {
	w.expectAsUnused(http.MethodPost, func(command string) string { return pathAdminQueues + "/" + command + "/dlq/requeue?limit=1000" })
}

// cleanupCase: tenant A holds a finished task whose retention has ended, the
// one kind of task a cleanup removes. The cleanup of another tenant, with
// the largest limit and the latest cutoff the route accepts, removes
// nothing; a cutoff later than now is refused; tenant A's own cleanup then
// removes the task, which shows the others had something to leave alone.
func (w *isolationWorld) cleanupCase() {
	sweep := map[string]any{keyLimit: 100000}
	for _, admin := range []string{w.adminB, w.adminC} {
		r := w.call(http.MethodPost, pathCleanup, admin, sweep)
		w.expect(r, http.StatusOK, "", "cleanup by another tenant")
		if r.body[keyDeleted] != float64(0) {
			w.t.Fatalf("the cleanup of another tenant removed %v tasks: %s", r.body[keyDeleted], r.raw)
		}
	}
	future := w.call(http.MethodPost, pathCleanup, w.adminB, map[string]any{keyLimit: 100000, keyBefore: "2999-01-01T00:00:00Z"})
	w.expect(future, http.StatusBadRequest, "", "cleanup with a cutoff in the future")

	own := w.call(http.MethodPost, pathCleanup, w.adminA, sweep)
	w.expect(own, http.StatusOK, "", "cleanup by tenant A")
	switch {
	case own.body[keyDeleted] == float64(1):
		gone := w.call(http.MethodGet, pathTasks+"/"+w.pastRetention, w.adminA, nil)
		w.expect(gone, http.StatusNotFound, "", "the task whose retention has ended, after its tenant's cleanup")
	case time.Since(w.opened) < backgroundCleanupEvery:
		// The server's own sweep takes the same task, but it cannot have
		// run before its first interval ended.
		w.t.Fatalf("tenant A's cleanup removed %v tasks, want the one whose retention has ended: %s", own.body[keyDeleted], own.raw)
	default:
		w.t.Log("the server's own sweep ran before this case, so tenant A's cleanup had nothing left to show")
	}
	// Tenant A's own cleanup is in its trail.
	w.baseline[keyTrail] = w.snapshot()[keyTrail]
}

// auditCase: the trail of tenant B has what administrators of tenant B did, and
// the one of a tenant that did nothing is empty. An action of tenant B on a
// task of tenant A is recorded like one on a task that does not exist: with
// the ID that tenant B sent and nothing that the server knows about the task.
func (w *isolationWorld) auditCase() {
	if nothing := w.call(http.MethodGet, pathAudit, w.adminC, nil); nothing.status != http.StatusOK || nothing.raw != `{"records":[]}` {
		w.t.Fatalf("trail of a tenant that did nothing: %d %s", nothing.status, nothing.raw)
	}
	tried := map[string]bool{uuid.NewString(): true, w.tasks[taskReady]: true, w.tasks[taskClaimed]: true}
	for id := range tried {
		w.call(http.MethodDelete, pathAdminTask(id), w.adminB, nil)
	}
	refused := 0
	for _, record := range w.trail(w.adminB, "") {
		if record.TenantID != isoTenantB || record.Actor != adminSubject(isoTenantB) {
			w.t.Errorf("tenant B reads a record of somebody else: %+v", record)
		}
		if record.Action != audit.TaskDelete || !tried[record.Target] {
			continue
		}
		refused++
		if record.Code != domain.ErrTaskNotFound.Code || record.Detail != nil {
			w.t.Errorf("the record of a refused delete tells tenant B about the task: %+v", record)
		}
	}
	if refused != len(tried) {
		w.t.Errorf("%d of the %d refused deletes have a record", refused, len(tried))
	}
	for _, record := range w.trail(w.adminA, "") {
		if record.TenantID != isoTenantA || record.Actor != adminSubject(isoTenantA) {
			w.t.Errorf("tenant A reads a record of somebody else: %+v", record)
		}
	}
}
