package ops

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	"github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/onenode"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The auth providers of the node. What they say about a token is set for each request.
const (
	producerProvider = "port-producer"
	workerProvider   = "port-worker"
)

// scripted is a validator that says what the one behind it does.
type scripted struct{ now auth.Validator }

func (v *scripted) Validate(token string) (*auth.Claims, error) { return v.now.Validate(token) }

// node is a real server whose store holds what that of the vectors does.
type node struct {
	t   *testing.T
	app *server.Application
	db  *pebblestore.DB
	// fills is the API that the requests go to that fill the store.
	fills http.Handler

	producer, worker scripted
	// changed says that the last request may have changed something, and began when it came.
	changed bool
	began   time.Time
	// filled is when the store got what it holds.
	filled  time.Time
	cleared int
	// cursors has the cursor of this node for each one of the vectors: it names what the store
	// calls a task, and that depends on the time and on what came before.
	cursors map[string]string
}

// newNode returns a node that has not started yet, and its settings.
func newNode(t *testing.T) (*node, func(*config.Config)) {
	t.Helper()
	n := &node{t: t, changed: true, cursors: map[string]string{}}
	auth.RegisterProvider(producerProvider, func(json.RawMessage) (auth.Validator, error) { return &n.producer, nil })
	auth.RegisterProvider(workerProvider, func(json.RawMessage) (auth.Validator, error) { return &n.worker, nil })
	return n, func(cfg *config.Config) {
		configure(cfg)
		cfg.ProducerAuthProvider, cfg.WorkerAuthProvider = producerProvider, workerProvider
		cfg.Audit.RetentionSeconds = math.MaxInt32
	}
}

func realServer(t *testing.T) *node {
	t.Helper()
	n, settings := newNode(t)
	return n.runs(onenode.New(t, settings).App)
}

// serverWithoutWorkers has no validator for the tokens of workers, and so no stream for them.
func serverWithoutWorkers(t *testing.T) *node {
	t.Helper()
	n, settings := newNode(t)
	cfg := &config.Config{
		Timezone: "UTC", LogLevel: "error", LogFormat: "json", Env: "dev", WorkerAudience: "codeq-worker", PersistenceProvider: "pebble",
		PersistenceConfig: json.RawMessage(`{"path":` + strconv.Quote(t.TempDir()) + `}`),
	}
	settings(cfg)
	cfg.WorkerAuthProvider = ""
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	app, err := server.NewApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.TracingShutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	server.SetupMappings(app)
	n.runs(app)
	// Who fills the store needs a worker, so that API knows one.
	n.fills = newServer(&server.Application{
		Config: cfg, Logger: app.Logger, TZ: app.TZ, RateLimits: app.RateLimits, ProducerValidator: &n.producer, WorkerValidator: &n.worker, Audit: app.Audit,
		Scheduler: app.Scheduler, Results: app.Results, Queues: app.Queues, Topics: app.Topics, TopicSubscriptions: app.TopicSubscriptions, Messages: app.Messages, Schedules: app.Schedules, Callbacks: app.Callbacks,
	})
	return n
}

func (n *node) runs(app *server.Application) *node {
	store, _ := inside[auditapp.Store](app.Audit, "store").(*pebblestore.AuditStore)
	n.app, n.fills, n.db = app, app.Engine, inside[[]*pebblestore.DB](store, "shards")[0]
	return n
}

func (n *node) serve(request *http.Request, tokens validators) *httptest.ResponseRecorder {
	n.producer.now, n.worker.now = tokens.producer, tokens.worker
	recorder := httptest.NewRecorder()
	n.app.Engine.ServeHTTP(recorder, request)
	return recorder
}

// limit has the node let nobody through for so long, or everybody again.
func (n *node) limit(wait time.Duration) {
	api := &ratelimit.API{}
	if wait > 0 {
		api = refusing(wait)
	}
	*insideOf[ratelimit.Limiter](n.app.RateLimits, "limiter") = inside[ratelimit.Limiter](api, "limiter")
	*insideOf[map[string]ratelimit.Bucket](n.app.RateLimits, "buckets") = inside[map[string]ratelimit.Bucket](api, "buckets")
}

// fillAgain is after how long the store is filled anew, long before the lease in it runs out.
const fillAgain = 15 * time.Second

// prepare has the node hold what the vectors find. Its trail has to be the same before each
// request, because the one before can have been refused.
func (n *node) prepare() {
	n.t.Helper()
	if n.changed || time.Since(n.filled) > fillAgain {
		n.clear()
		n.filled = time.Now()
		n.must(fill(n.fills, func(claims string) {
			both := says{Args{[]byte(claims)}.claims(0), nil, new(string)}
			n.producer.now, n.worker.now = both, both
		}, n.app.Scheduler, n.db))
		n.changed = false
		return
	}
	n.must(fillTrail(n.db))
}

func (n *node) must(err error) {
	n.t.Helper()
	if err != nil {
		n.t.Fatal(err)
	}
}

// clear removes everything of both tenants.
func (n *node) clear() {
	n.t.Helper()
	ctx := n.t.Context()
	for _, tenant := range []string{theTenant, theOtherTenant} {
		for _, queue := range every(n, func(cursor string) ([]domain.QueueStats, string, error) {
			page, err := n.app.Scheduler.ListQueues(ctx, domain.QueueQuery{TenantID: tenant, Cursor: cursor})
			if err != nil {
				return nil, "", err
			}
			return page.Queues, page.NextCursor, nil
		}) {
			n.clearQueue(tenant, queue.Command)
		}
		for _, topic := range every(n, func(cursor string) (names []string, next string, err error) {
			page, err := n.app.Topics.List(ctx, tenant, 0, cursor)
			for _, topic := range page.Topics {
				names = append(names, topic.TopicName)
			}
			return names, page.NextCursor, err
		}) {
			for _, name := range every(n, func(cursor string) (names []string, next string, err error) {
				page, err := n.app.TopicSubscriptions.List(ctx, tenant, topic, 0, cursor)
				for _, subscription := range page.Subscriptions {
					names = append(names, subscription.Name)
				}
				return names, page.NextCursor, err
			}) {
				n.must(n.app.TopicSubscriptions.Delete(ctx, tenant, topic, name, "", true))
			}
			n.must(n.app.Topics.Delete(ctx, tenant, topic))
		}
		schedules, err := n.app.Schedules.List(ctx, tenant)
		n.must(err)
		for _, found := range schedules {
			n.must(n.app.Schedules.Delete(ctx, tenant, found.Name))
		}
	}
	for _, id := range n.keys("codeq/tasks/") {
		n.must(n.app.Scheduler.DeleteTask(ctx, id))
	}
	if n.cleared++; n.cleared%200 == 0 { // what is deleted is in the way of every listing until then
		n.must(n.db.Raw().Compact([]byte("codeq/"), []byte("codeq0"), false))
	}
	// What no request can remove: the callbacks, and what is left of the keys of tasks.
	for _, prefix := range []string{"codeq/outbox/", "codeq/idempo/", "codeq/dedupe/"} {
		for _, rest := range n.keys(prefix) {
			n.must(n.db.Delete([]byte(prefix + rest)))
		}
	}
}

// keys returns what follows the prefix in the keys of the store that have it.
func (n *node) keys(prefix string) []string {
	n.t.Helper()
	each, err := n.db.Iter([]byte(prefix), []byte(strings.TrimSuffix(prefix, "/")+"0"))
	n.must(err)
	var all []string
	for valid := each.First(); valid; valid = each.Next() {
		all = append(all, strings.TrimPrefix(string(each.Key()), prefix))
	}
	n.must(each.Close())
	return all
}

// clearQueue leaves nothing in the hands of a worker, because such a task cannot be deleted.
func (n *node) clearQueue(tenant string, command domain.Command) {
	n.t.Helper()
	ctx := n.t.Context()
	n.must(n.app.Queues.Resume(ctx, command, tenant, "root", ""))
	for _, task := range every(n, func(cursor string) ([]*domain.Task, string, error) {
		page, err := n.app.Scheduler.ListTasks(ctx, command, tenant, domain.QueueStateInProgress, nil, 100, cursor)
		if err != nil {
			return nil, "", err
		}
		return page.Tasks, page.NextCursor, nil
	}) {
		_, err := n.app.Scheduler.NackTask(ctx, task.ID, task.WorkerID, tenant, coretask.Nack{NotRetryable: true})
		n.must(err)
	}
}

// every returns what is on all pages.
func every[T any](n *node, page func(cursor string) ([]T, string, error)) []T {
	n.t.Helper()
	var all []T
	for cursor := ""; ; {
		found, next, err := page(cursor)
		n.must(err)
		all = append(all, found...)
		if cursor = next; cursor == "" {
			return all
		}
	}
}

// answer sends the request of a vector to the node, and returns its answer in the form in which
// the vectors have it, but for the calls.
func (n *node) answer(v vector) []string {
	n.t.Helper()
	in := make(Args, len(v.In))
	for i := range v.In {
		in[i] = v.In[i]
	}
	in[1] = []byte(n.withCursor(in.Text(1)))
	var tokens validators
	var body []byte
	headers, token := http.Header{}, ""
	if v.Op == "http.request" {
		both := says{in.claims(2), nil, new(string)}
		headers.Set("Authorization", "Bearer t")
		tokens, body = validators{both, both}, in.Bytes(3)
	} else {
		for name, value := range decoded[map[string]string](in, 2) {
			headers.Set(name, value)
		}
		tokens = validators{in.validator(3, &token), in.validator(4, &token)}
		n.app.Config.DevAllowRoleHeader = in.Bool(5)
		n.limit(time.Duration(in.Int64(6)))
		defer func() {
			n.app.Config.DevAllowRoleHeader = false
			n.limit(0)
		}()
	}
	request := newRequest(in.Text(0), in.Text(1), headers, body)
	n.began = time.Now()
	r := response{n.serve(request, tokens), &asked{calls: []call{}}, newIDs(in), ""}
	if id := r.Header().Get(idHeader); id != headers.Get(idHeader) {
		r.madeUp = id
	}
	answer := r.brief()
	if v.Op == "http.access" {
		answer = r.whole(&token)
	}
	var texts []string
	for _, field := range answer.Fields[:len(answer.Fields)-1] {
		texts = append(texts, string(field))
	}
	return texts
}

var (
	cursorOfPath = regexp.MustCompile(`([?&]cursor=)([^&]*)`)
	cursorOfPage = regexp.MustCompile(`"nextCursor":"([^"]*)"`)
)

func (n *node) withCursor(path string) string {
	return cursorOfPath.ReplaceAllStringFunc(path, func(part string) string {
		cursor := cursorOfPath.FindStringSubmatch(part)
		if text, err := url.QueryUnescape(cursor[2]); err == nil && n.cursors[text] != "" {
			return cursor[1] + url.QueryEscape(n.cursors[text])
		}
		return part
	})
}

// samePage puts the cursor of the vector in the place of the one that the node gives for the next
// page, which it notes.
func (n *node) samePage(answer, want string) string {
	got, other := cursorOfPage.FindStringSubmatch(answer), cursorOfPage.FindStringSubmatch(want)
	if got == nil || other == nil {
		return answer
	}
	n.cursors[other[1]] = got[1]
	return strings.Replace(answer, got[0], other[0], 1)
}

// left are the records that the request has left in the trail.
func (n *node) left() []audit.Record {
	n.t.Helper()
	stored, err := recordsOf(n.db)
	n.must(err)
	for _, record := range trail {
		delete(stored, string(auditKey(record)))
	}
	records := make([]audit.Record, 0, len(stored))
	for _, key := range sortedKeys(stored) {
		records = append(records, stored[key])
	}
	return records
}
