//nolint:goconst // the requests that fill the store are a table.
package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The tasks that are there. Those of the tenant acme are in the queue render, but for taskOfBytes.
const (
	// taskHeld is the one that the worker w1 has, taskDead is a dead letter, and taskDone is
	// done. taskReady waits for a worker, and taskDelayed for its time.
	taskHeld, taskDead, taskDone, taskReady, taskDelayed = "t1", "t2", "t3", "t4", "t5"
	// taskOfBytes has a payload that is no UTF-8.
	taskOfBytes = "t6"

	theQueue        = "render"
	theQueueOfBytes = "bytes"
	theTenant       = "acme"
	theOtherTenant  = "other"
	theTopic        = "orders"
)

var (
	// theTime is when the first of it came to be. Everything else came a millisecond after the
	// one before it.
	theTime = time.Date(2026, 10, 19, 12, 30, 59, 123456789, time.UTC)
	// theNow is the time of every request.
	theNow = theTime.Add(time.Second)
)

const (
	// #nosec G101 -- the claims of a token that nobody signed
	rootClaims = `{"sub":"root","tid":"acme","role":"ADMIN","eventTypes":["*","cf-build"]}`
	// #nosec G101 -- the claims of a token that nobody signed
	workerClaims = `{"sub":"w1","tid":"acme","scope":"codeq:claim codeq:nack codeq:result","eventTypes":["*"]}`
	// #nosec G101 -- the claims of a token that nobody signed
	otherClaims = `{"sub":"root","tid":"other","role":"ADMIN"}`
)

// filling are the requests that put into a store what the vectors find in it.
var filling = []struct{ claims, method, path, body string }{
	{rootClaims, "PUT", "/admin/topics/orders", `{"priorityTiers":[0,5],"maxAttempts":5}`},
	{rootClaims, "PUT", "/admin/topics/orders/subscriptions/mail", `{"priorityTiers":[0,5],"maxAttempts":5}`},
	{rootClaims, "PUT", "/admin/topics/orders/subscriptions/search", `{"priorityTiers":[0,5],"maxAttempts":5}`},
	{rootClaims, "PUT", "/admin/topics/empty", `{"priorityTiers":[0],"maxAttempts":2}`},
	{rootClaims, "POST", "/topics/orders/publish", `{"messageId":"m7","payload":{"n":7}}`},
	{rootClaims, "PUT", "/admin/schedules/nightly", `{"cron":"0 3 * * *","timezone":"UTC","command":"render","payload":{"n":1}}`},
	{rootClaims, "PUT", "/admin/schedules/build", `{"cron":"0 3 * * *","timezone":"UTC","command":"cf-build","payload":{"n":1}}`},
	{rootClaims, "POST", "/tasks", `{"taskId":"t2","command":"render","payload":{"html":"<b>"},"priority":5,"maxAttempts":3}`},
	{workerClaims, "POST", "/tasks/claim", `{"commands":["render"]}`},
	{workerClaims, "POST", "/tasks/t2/nack", `{"retryable":false,"reason":"no <b>"}`},
	{rootClaims, "POST", "/tasks", `{"taskId":"t3","command":"render","payload":{"html":"<b>"},"priority":5,"maxAttempts":3}`},
	{workerClaims, "POST", "/tasks/claim", `{"commands":["render"]}`},
	{workerClaims, "POST", "/tasks/t3/result", `{"status":"COMPLETED","result":{"ok":true}}`},
	{rootClaims, "POST", "/tasks", `{"taskId":"t1","command":"render","payload":{"html":"<b>"},"priority":5,"maxAttempts":3}`},
	{workerClaims, "POST", "/tasks/claim", `{"commands":["render"]}`},
	{rootClaims, "POST", "/tasks", `{"taskId":"t4","command":"render","payload":{"n":4},"metadata":{"order":"42"}}`},
	{rootClaims, "POST", "/tasks", `{"taskId":"t5","command":"render","payload":{"n":5},"delaySeconds":3600}`},
	{rootClaims, "POST", "/admin/queues/parse/pause", `{"reason":"<late>"}`},
	{otherClaims, "POST", "/tasks", `{"taskId":"o1","command":"parse","payload":1}`},
}

// fill sends the requests to a server, and gives it the rest of what it holds, which no request
// can: a payload that is no UTF-8, callbacks that did not arrive, and a trail with these records
// only.
func fill(api http.Handler, tokens func(claims string), scheduler services.SchedulerService, db *pebblestore.DB) error {
	for _, step := range filling {
		tokens(step.claims)
		recorder := httptest.NewRecorder()
		api.ServeHTTP(recorder, newRequest(step.method, "/v1/codeq"+step.path, http.Header{"Authorization": {"Bearer t"}}, []byte(step.body)))
		if recorder.Code >= http.StatusMultipleChoices {
			return fmt.Errorf("%s %s: %d %s", step.method, step.path, recorder.Code, recorder.Body)
		}
	}
	if _, err := scheduler.CreateTask(context.Background(), theQueueOfBytes, "\"\xff\"", 0, "", 3, "", "", taskOfBytes, time.Time{}, 0, theTenant); err != nil {
		return err
	}
	return errors.Join(fillCallbacks(scheduler, db), fillTrail(db))
}

// The callbacks that are there: one that was given up, and one that is due a long time from now.
const (
	callbackFailed  = "evt-0011223344556677-t2"
	callbackPending = "evt-8899aabbccddeeff-t3"
)

func fillCallbacks(scheduler services.SchedulerService, db *pebblestore.DB) error {
	for id, taskID := range map[string]string{callbackFailed: taskDead, callbackPending: taskDone} {
		task, err := scheduler.GetTask(context.Background(), taskID)
		if err != nil {
			return err
		}
		task.Webhook = "https://hooks.example/a?b=c&d=e"
		event := callback.NewEvent(id, task, task.Error, nil, longAgo)
		delivery := callback.NewDelivery(event, task, time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC))
		delivery.RoundStartedAt, delivery.Attempts, delivery.LastAttemptAt, delivery.LastError = longAgo, 2, longAgo.Add(time.Second), "503 <b>"
		key := keyOutboxDue(&delivery)
		if id == callbackFailed {
			key = keyOutboxFailed(&delivery)
		}
		if err := errors.Join(db.Set(keyOutboxBody(id), encoded(event)), db.Set(key, encoded(delivery))); err != nil {
			return err
		}
	}
	return nil
}

// longAgo is the time of what no request has put there. No clock of a request comes near it.
var longAgo = time.Date(2026, 9, 1, 12, 0, 0, 500, time.UTC)

// trail is what the trail has.
var trail = []audit.Record{
	{ID: "e1", At: longAgo, TenantID: theTenant, Actor: "root", Action: audit.QueuePurge, Target: theQueue, RequestID: "r7", Outcome: audit.Succeeded, Detail: map[string]any{audit.DetailReason: "<late>", audit.DetailPurged: 2}},
	{ID: "e2", At: longAgo.Add(time.Second), TenantID: theOtherTenant, Actor: "root", Action: audit.TopicUpsert, Target: "Orders", RequestID: "r8", Outcome: audit.Succeeded, VersionAfter: 1},
	{ID: "e3", At: longAgo.Add(2 * time.Second), TenantID: theTenant, Actor: "ops", Action: audit.TopicUpsert, Target: theTopic, RequestID: "r9", Outcome: audit.Refused, Code: "invalid_topic"},
}

// fillTrail has nothing in the trail but these records.
func fillTrail(db *pebblestore.DB) error {
	stored, err := recordsOf(db)
	for key := range stored {
		err = errors.Join(err, db.Delete([]byte(key)))
	}
	for _, record := range trail {
		err = errors.Join(err, db.Set(auditKey(record), encoded(record)))
	}
	return err
}

// recordsOf returns the records of the trail by their keys.
func recordsOf(db *pebblestore.DB) (map[string]audit.Record, error) {
	const prefix = "codeq/admin/audit/"
	each, err := db.Iter([]byte(prefix), []byte("codeq/admin/audit0"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = each.Close() }()
	all := map[string]audit.Record{}
	for valid := each.First(); valid; valid = each.Next() {
		all[string(each.Key())] = decoded[audit.Record](Args{each.Value()}, 0)
	}
	return all, each.Error()
}

// storage is that of a server: the store of internal/storage/adapter/pebble, in memory and with a
// clock that stands still.
type storage struct {
	*asked

	db      *pebblestore.DB
	tasks   *pebblestore.TaskRepository
	results *pebblestore.ResultRepository
	topics  *pebblestore.TopicStore
	queues  *pebblestore.QueueStateStore
	outbox  *pebblestore.Outbox
	now     time.Time
	// found are the records of the trail that were there before the request.
	found map[string]audit.Record
}

// openStorage opens what is in files like the server does when it starts.
func openStorage(cfg *config.Config, files vfs.FS) *storage {
	db, err := pebblestore.Open(pebblestore.Options{Path: storePath, FS: files, CacheBytes: 1 << 20, MemTableBytes: 1 << 20})
	check(err)
	s := &storage{asked: &asked{calls: []call{}}, db: db, now: theNow}
	declared := declaredLimits(cfg)
	s.topics = pebblestore.NewTopicStore(db)
	s.topics.SetLimits(declared)
	s.queues, err = pebblestore.OpenQueueStateStore(db)
	check(err)
	inFlight := pebblestore.NewInFlight(declared.TenantMaxInFlight)
	*insideOf[func() time.Time](inFlight, "now") = s.clock
	db.CountWaitingIn(pebblestore.NewWaitingTasks(declared))
	db.SetTopicPolicyReader(s.topics)
	db.SetPolicyDefaults(policyDefaults(cfg))
	db.ShareInFlight(inFlight)
	check(db.SetAbsoluteExpiryCapacity(cfg.AbsoluteIdentityBudget, "0"))
	*insideOf[func() time.Time](db, "expiryNow") = s.clock
	s.tasks, err = pebblestore.OpenTaskRepository(db, time.UTC, cfg.BackoffPolicy, cfg.BackoffBaseSeconds, cfg.BackoffMaxSeconds)
	check(err)
	*insideOf[func() time.Time](s.tasks, "clock") = s.clock
	s.results = pebblestore.NewResultRepository(db, time.UTC)
	*insideOf[func() time.Time](s.results, "clock") = s.clock
	s.outbox = pebblestore.NewOutbox(db)
	*insideOf[func() time.Time](s.outbox, "clock") = s.clock
	s.found, err = recordsOf(db)
	check(err)
	return s
}

const storePath = "store"

// broken is an error of the oracle itself. It is no answer, so Ask does not catch it.
type broken struct{ error }

func check(err error) {
	if err != nil {
		panic(broken{err})
	}
}

func (s *storage) clock() time.Time { return s.now }

func (s *storage) close() { check(s.db.Close()) }

// filled has the files of a store that has everything in it.
var filled = sync.OnceValue(func() vfs.FS {
	files, claims := vfs.NewMem(), new(says)
	*claims = says{nil, nil, new(string)}
	cfg := newConfig()
	s := openStorage(cfg, files)
	s.now = theTime.Add(-time.Millisecond)
	app := newApplication(cfg, validators{claims, claims}, s)
	check(fill(newServer(app), func(text string) {
		claims.claims, s.now = Args{[]byte(text)}.claims(0), s.now.Add(time.Millisecond)
	}, app.Scheduler, s.db))
	s.close()
	return files
})

// newStorage returns a store of its own that has everything in it.
func newStorage(cfg *config.Config) *storage {
	files := vfs.NewMem()
	_, err := vfs.Clone(filled(), files, storePath, storePath)
	check(err)
	return openStorage(cfg, files)
}

// left adds what the request has left in the trail to what was asked. The ID of a record is left
// out.
func (s *storage) left() {
	stored, err := recordsOf(s.db)
	check(err)
	for _, key := range sortedKeys(stored) {
		if _, before := s.found[key]; !before {
			record := stored[key]
			record.ID = ""
			s.record("AppendAudit", "record", record)
		}
	}
}

// generated is an ID that the server makes up.
var generated = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// ids gives the IDs that the server has made up the same names each time: the first one is
// 00000000-0000-0000-0000-000000000001, the next one ends with 2, and so on. They are as long as
// the ones in whose place they are.
type ids struct {
	// question has the IDs that came with the request, and those stay.
	question string
	names    map[string]string
}

func newIDs(question Args) *ids { return &ids{question: string(bytes.Join(question, []byte{0}))} }

func (n *ids) plain(text []byte) []byte {
	return generated.ReplaceAllFunc(text, func(id []byte) []byte {
		if strings.Contains(n.question, string(id)) {
			return id
		}
		if n.names == nil {
			n.names = map[string]string{}
		}
		name, known := n.names[string(id)]
		if !known {
			name = fmt.Sprintf("00000000-0000-0000-0000-%012d", len(n.names)+1)
			n.names[string(id)] = name
		}
		return []byte(name)
	})
}
