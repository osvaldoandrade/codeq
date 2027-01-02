package ops

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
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

// node is a real server whose storage is made to hold what that of the vectors does.
type node struct {
	t *testing.T
	*onenode.Server

	producer, worker scripted
	// lacks is what the storage does not have, because the last request was to create it, and
	// changed says that this request may have changed something.
	lacks   string
	changed bool
}

func realServer(t *testing.T) *node {
	t.Helper()
	n := &node{t: t, changed: true}
	auth.RegisterProvider(producerProvider, func(json.RawMessage) (auth.Validator, error) { return &n.producer, nil })
	auth.RegisterProvider(workerProvider, func(json.RawMessage) (auth.Validator, error) { return &n.worker, nil })
	n.Server = onenode.New(t, func(cfg *config.Config) {
		configure(cfg)
		cfg.ProducerAuthProvider, cfg.WorkerAuthProvider = producerProvider, workerProvider
	})
	return n
}

const (
	// #nosec G101 -- the claims of a token that nobody signed
	rootClaims = `{"sub":"root","tid":"acme","role":"ADMIN","eventTypes":["*","cf-build"]}`
	// #nosec G101 -- the claims of a token that nobody signed
	workerClaims = `{"sub":"w1","tid":"acme","scope":"codeq:claim codeq:nack codeq:result","eventTypes":["*"]}`
)

func (n *node) serve(request *http.Request, tokens validators) *httptest.ResponseRecorder {
	n.producer.now, n.worker.now = tokens.producer, tokens.worker
	recorder := httptest.NewRecorder()
	n.App.Engine.ServeHTTP(recorder, request)
	return recorder
}

// send is a request whose token has these claims.
func (n *node) send(claims, method, path, body string) (status int, answer string) {
	n.t.Helper()
	both := says{Args{[]byte(claims)}.claims(0), nil, new(string)}
	recorder := n.serve(newRequest(method, path, http.Header{"Authorization": {"Bearer t"}}, []byte(body)), validators{both, both})
	return recorder.Code, recorder.Body.String()
}

// does sends a request of the administrator, or of the worker, that has to succeed.
func (n *node) does(claims, method, path, body string) {
	n.t.Helper()
	if status, answer := n.send(claims, method, "/v1/codeq"+path, body); status >= http.StatusMultipleChoices {
		n.t.Fatalf("%s %s: %d %s", method, path, status, answer)
	}
}

// tries is does for a request that can find nothing to do.
func (n *node) tries(claims, method, path, body string) {
	n.t.Helper()
	status, answer := n.send(claims, method, "/v1/codeq"+path, body)
	if status >= http.StatusMultipleChoices && status != http.StatusNotFound && status != http.StatusConflict {
		n.t.Fatalf("%s %s: %d %s", method, path, status, answer)
	}
}

// clear removes every task, pause, topic and schedule of the tenant.
func (n *node) clear() {
	n.t.Helper()
	for _, id := range []string{taskHeld, taskDead, taskDone, taskOfBytes} {
		if task, err := n.App.Scheduler.GetTask(n.t.Context(), id); err == nil && task.Status == domain.StatusInProgress {
			if _, err := n.App.Scheduler.NackTask(n.t.Context(), id, task.WorkerID, task.TenantID, coretask.Nack{NotRetryable: true}); err != nil {
				n.t.Fatal(err)
			}
		}
		n.tries(rootClaims, "DELETE", "/admin/tasks/"+id, "")
	}
	page, err := n.App.Scheduler.ListQueues(n.t.Context(), domain.QueueQuery{TenantID: theTenant})
	if err != nil {
		n.t.Fatal(err)
	}
	for _, queue := range page.Queues {
		at := "/admin/queues/" + url.PathEscape(string(queue.Command))
		n.does(rootClaims, "POST", at+"/resume", "")
		for _, state := range []string{"ready", "delayed", "dlq"} {
			n.does(rootClaims, "POST", at+"/purge?limit=1000&state="+state, "")
		}
	}
	for _, name := range []string{"mail", "search"} {
		n.tries(rootClaims, "DELETE", "/admin/topics/orders/subscriptions/"+name+"?deletionPolicy=Delete&purge=true", "")
	}
	n.tries(rootClaims, "DELETE", "/admin/topics/orders?deletionPolicy=Delete", "")
	for _, name := range []string{"nightly", "build"} {
		n.tries(rootClaims, "DELETE", "/admin/schedules/"+name, "")
	}
}

// prepare has the server store what the vectors find, except for what the request creates.
func (n *node) prepare(method, path string) {
	n.t.Helper()
	_, lacks, _ := strings.Cut(path, "/admin")
	switch {
	case strings.Contains(path, "/claim"):
		lacks = "claim"
	case method != http.MethodPut:
		lacks = ""
	}
	if lacks == n.lacks && !n.changed {
		return
	}
	n.clear()
	n.fillTasks(lacks)
	n.fillTopics(lacks)
	for name, command := range map[string]string{"nightly": theQueue, "build": "cf-build"} {
		n.creates(lacks, "/schedules/"+name, `{"cron":"0 3 * * *","timezone":"UTC","command":"`+command+`","payload":{"n":1}}`)
	}
	n.lacks = lacks
}

// fillTasks creates the three tasks, and lets the worker claim the last one unless the request
// does.
func (n *node) fillTasks(lacks string) {
	n.t.Helper()
	for _, task := range [][3]string{{taskDead, "/nack", `{"retryable":false,"reason":"no <b>"}`}, {taskDone, "/result", `{"status":"COMPLETED","result":{"ok":true}}`}, {taskHeld, "", ""}} {
		n.does(rootClaims, "POST", "/tasks", `{"taskId":"`+task[0]+`","command":"render","payload":{"html":"<b>"},"priority":5,"maxAttempts":3}`)
		if task[1] != "" || lacks != "claim" {
			n.does(workerClaims, "POST", "/tasks/claim", `{"commands":["render"]}`)
		}
		if task[1] != "" {
			n.does(workerClaims, "POST", "/tasks/"+task[0]+task[1], task[2])
		}
	}
}

func (n *node) fillTopics(lacks string) {
	n.t.Helper()
	const policy = `{"priorityTiers":[0,5],"maxAttempts":5}`
	if lacks == "/topics/orders" {
		return
	}
	n.does(rootClaims, "PUT", "/admin/topics/orders", policy)
	for _, name := range []string{"mail", "search"} {
		n.creates(lacks, "/topics/orders/subscriptions/"+name, policy)
	}
}

// creates puts a resource, unless the request does.
func (n *node) creates(lacks, resource, body string) {
	n.t.Helper()
	if lacks != resource {
		n.does(rootClaims, "PUT", "/admin"+resource, body)
	}
}

// own are the fields that every server fills in for itself.
var own = regexp.MustCompile(`"(createdAt|updatedAt|finishedAt|claimedAt|endedAt|leaseUntil|completedAt|cancelRequestedAt|pausedAt|nextRunAt|id|messageId|taskId|at)":"[^"]*"`)

// unlike are the requests to which the node gives another answer than the vectors have, and
// the reason.
var unlike = []struct {
	why string
	is  func(v vector) bool
}{
	{"the trail has what the test has done", func(v vector) bool { return onPath(v, "/admin/audit") && v.status() == "200" }},
	{"no callback has failed", func(v vector) bool { return onPath(v, "/admin/callbacks") && v.status() < "300" }},
	{"the settings of a node have validators", func(v vector) bool { return v.Op == "http.access" && (isNone(v.In[3]) || isNone(v.In[4])) }},
	{"the settings of this node have no rates", func(v vector) bool { return v.Op == "http.access" && string(v.In[6]) != "0" }},
}

func isNone(said text) bool { return string(said) == "none" }

func onPath(v vector, prefix string) bool {
	return strings.HasPrefix(string(v.In[1]), "/v1/codeq"+prefix)
}

func (v vector) status() string { return string(v.Out[0]) }

// answer sends the request of a vector to the node, and returns its answer in the form in which
// the vectors have it.
func (n *node) answer(v vector) (status, answer, headers string) {
	method, path := string(v.In[0]), string(v.In[1])
	if v.Op == "http.request" {
		code, body := n.send(string(v.In[2]), method, path, string(v.In[3]))
		return strconv.Itoa(code), body, ""
	}
	in, given := make(Args, len(v.In)), http.Header{}
	for i := range v.In {
		in[i] = v.In[i]
	}
	for name, value := range decoded[map[string]string](in, 2) {
		given.Set(name, value)
	}
	n.Config.DevAllowRoleHeader = in.Bool(5)
	defer func() { n.Config.DevAllowRoleHeader = false }()
	token := ""
	r := response{n.serve(newRequest(method, path, given, nil), validators{in.validator(3, &token), in.validator(4, &token)}), &asked{}, ""}
	if id := r.Header().Get(idHeader); id != given.Get(idHeader) {
		r.madeUp = id
	}
	whole := r.whole(&token)
	return strconv.Itoa(r.Code), r.text(), string(whole.Fields[2]) + string(whole.Fields[3])
}

// last is the record that the last administrative action left.
func (n *node) last() audit.Record {
	n.t.Helper()
	page, err := n.App.Audit.List(n.t.Context(), audit.Query{AllTenants: true, Limit: 1})
	if err != nil || len(page.Records) == 0 {
		n.t.Fatalf("the trail has no record: %v", err)
	}
	return page.Records[0]
}

// sameRecords compares what a request has left in the trail. before and got are the last records
// before and after it.
func sameRecords(t *testing.T, v vector, before, got audit.Record) {
	t.Helper()
	var calls []struct {
		Call string `json:"call"`
		With struct {
			Record  audit.Record `json:"record"`
			Refused bool         `json:"refused"`
		} `json:"with"`
	}
	if err := json.Unmarshal(v.Out[len(v.Out)-1], &calls); err != nil {
		t.Fatal(err)
	}
	var want audit.Record
	for _, c := range calls {
		if c.Call == "AppendAudit" && !c.With.Refused {
			want = c.With.Record
		}
	}
	if got.ID == before.ID {
		got = audit.Record{}
	}
	for _, r := range []*audit.Record{&got, &want} {
		r.ID, r.At = "", time.Time{}
		for _, name := range []string{audit.DetailTaskID, audit.DetailBefore} {
			if r.Detail[name] != nil {
				r.Detail[name] = "*"
			}
		}
	}
	if want.RequestID == "new" && len(got.RequestID) == 32 {
		got.RequestID = want.RequestID
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s %.300q leaves another record\n  node   %+v\n  vector %+v", v.Op, v.In, got, want)
	}
}

// TestARealServerAnswersTheSame sends the requests of the vectors to a node with a store.
func TestARealServerAnswersTheSame(t *testing.T) {
	real, subjects := realServer(t), stored(t)
	seen := make([]int, len(unlike))
	for _, v := range slices.Concat(subjects["requests"], subjects["access"]) {
		if !strings.HasPrefix(v.Op, "http.") {
			continue
		}
		if i := slices.IndexFunc(unlike, func(other struct {
			why string
			is  func(v vector) bool
		},
		) bool {
			return other.is(v)
		}); i >= 0 {
			seen[i]++
			continue
		}
		real.prepare(string(v.In[0]), string(v.In[1]))
		filled := real.last()
		status, answer, headers := real.answer(v)
		real.changed = v.In[0][0] != 'G' && status < "300"
		want := [3]string{v.status(), string(v.Out[1])}
		if v.Op == "http.access" {
			want[2] = string(v.Out[2]) + string(v.Out[3])
		}
		if strings.Contains(want[1], `"before":"now"`) {
			answer = before.ReplaceAllString(answer, `"before":"now"`)
		}
		sameRecords(t, v, filled, real.last())
		if got := [3]string{status, own.ReplaceAllString(answer, `"$1":"*"`), headers}; got != [3]string{want[0], own.ReplaceAllString(want[1], `"$1":"*"`), want[2]} {
			t.Errorf("%s %.300q\n  node   %q\n  vector %q", v.Op, v.In, got, want)
		}
	}
	for i, count := range seen {
		if count == 0 {
			t.Errorf("there is no request of which %q", unlike[i].why)
		}
	}
}

var before = regexp.MustCompile(`"before":"[^"]*"`)
