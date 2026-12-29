package server

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	backupapp "github.com/osvaldoandrade/codeq/internal/application/backup"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/http/health"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file compare the OpenAPI document with the server: its
// routes, its tokens, its error codes and its fields, and the examples in the
// document and in README.md. What the server answers is compared in every test
// of this package that calls one, because openapi.Check stands in front of each,
// and what it sends to a webhook in every test with an eventReceiver.

// operationsByRoute returns the operations of the document by the method and the
// path of their route, as the router writes them.
func operationsByRoute(d *openapi.Document) map[string]*openapi.Operation {
	braces := strings.NewReplacer("{", ":", "}", "")
	operations := map[string]*openapi.Operation{}
	for _, o := range d.Operations {
		operations[o.Method+" "+braces.Replace(o.Path)] = o
	}
	return operations
}

// undescribedRoutes compares the registered routes with the document. missing
// are the routes that it neither describes nor excludes; stale are the
// operations and the exclusions without a route.
func undescribedRoutes(routes gin.RoutesInfo, d *openapi.Document) (missing, stale []string) {
	known := map[string]bool{}
	for route := range operationsByRoute(d) {
		known[route] = true
	}
	for route := range openapi.Excluded {
		known[route] = true
	}
	for _, route := range routes {
		key := route.Method + " " + route.Path
		if !known[key] {
			missing = append(missing, key)
		}
		delete(known, key)
	}
	slices.Sort(missing)
	return missing, slices.Sorted(maps.Keys(known))
}

// needsRaft reports whether a server without Raft refuses every request for an
// operation. These are the ones about the members of a cluster, and
// internal/server/http/cluster has the tests that skip them here.
func needsRaft(o *openapi.Operation) bool {
	return strings.HasPrefix(o.Path, adminPrefix+"cluster/") && o.Path != pathBackup
}

func TestOpenAPIDescribesEveryRoute(t *testing.T) {
	d := openapi.API(t)
	everything := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Console.Enabled = true })
	missing, stale := undescribedRoutes(everything.engine.Routes(), d)
	for _, route := range missing {
		t.Errorf("api/openapi/codeq.v1.yaml does not describe %s: add the operation, or the route and a reason to openapi.Excluded", route)
	}
	for _, route := range stale {
		t.Errorf("%s is not a registered route: remove it from api/openapi/codeq.v1.yaml or from openapi.Excluded", route)
	}
	for route, reason := range openapi.Excluded {
		if operationsByRoute(d)[route] != nil || reason == "" {
			t.Errorf("%s is excluded from the document, so it needs a reason and no operation", route)
		}
	}

	// The comparison finds a route without an operation and the reverse.
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	noop := func(*gin.Context) {}
	engine.GET("/v1/codeq/tasks/:id", noop)
	engine.PATCH("/v1/codeq/tasks/:id", noop)
	engine.GET("/v1/codeq/tasks/:id/history", noop)
	missing, stale = undescribedRoutes(engine.Routes(), d)
	if want := []string{"GET /v1/codeq/tasks/:id/history", "PATCH /v1/codeq/tasks/:id"}; !slices.Equal(missing, want) {
		t.Errorf("routes without an operation: %q, want %q", missing, want)
	}
	if want := len(d.Operations) + len(openapi.Excluded) - 1; len(stale) != want {
		t.Errorf("%d operations and exclusions without a route, want all %d but the registered one", len(stale), want)
	}
}

// TestPathsThatOpenAPIDoesNotHave asks for them, and openapi.Check holds the
// answers to what the introduction of the document says.
func TestPathsThatOpenAPIDoesNotHave(t *testing.T) {
	s := newBindingSuite(t)
	s.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for request, want := range map[string]int{
		"GET /v1/codeq/nothing":          http.StatusNotFound,
		"PATCH /v1/codeq/tasks":          http.StatusNotFound,
		"GET /v1/codeq/admin/schedules/": http.StatusMovedPermanently,
		"POST /v1/codeq/tasks/":          http.StatusTemporaryRedirect,
	} {
		method, path, _ := strings.Cut(request, " ")
		if r := s.call(method, path, staticProducerTok, nil); r.status != want {
			t.Errorf("%s: %d %s, want %d", request, r.status, r.raw, want)
		}
	}
}

// TestOpenAPIHasTheErrorCodes: the document has the codes of the server, in their
// order. An answer has the ones with its status that the route can give, the same
// in its schema as in its text.
func TestOpenAPIHasTheErrorCodes(t *testing.T) {
	d := openapi.API(t)
	if got := openapi.Values(d.Schemas["Error"], "error"); !slices.Equal(got, domain.ErrorCodes()) {
		t.Errorf("the document has the codes\n  %q\nthe server has\n  %q", got, domain.ErrorCodes())
	}
	explained := regexp.MustCompile("`([a-z_]+)`:")
	unanswered := domain.ErrorCodes()
	for _, o := range d.Operations {
		for status, response := range o.Responses {
			if status < http.StatusBadRequest {
				continue
			}
			var inText, inSchema []string
			for _, match := range explained.FindAllStringSubmatch(response.Description, -1) {
				inText = append(inText, match[1])
			}
			if response.Body != nil {
				inSchema = openapi.Values(response.Body.Schema, "error")
			}
			slices.Sort(inText)
			slices.Sort(inSchema)
			if len(inSchema) == 0 || !slices.Equal(inSchema, inText) {
				t.Errorf("%s, %d: the schema has the codes %q and the description %q", o.ID, status, inSchema, inText)
			}
			for _, code := range inSchema {
				if want := apierror.Status(code); want != status {
					t.Errorf("%s has %s under %d, and the server answers it with %d", o.ID, code, status, want)
				}
			}
			unanswered = slices.DeleteFunc(unanswered, func(code string) bool { return slices.Contains(inSchema, code) })
		}
	}
	// Only a stream answers these.
	if want := []string{domain.ErrBatchRefused.Code, domain.ErrNotLeader.Code}; !slices.Equal(unanswered, want) {
		t.Errorf("no operation has the codes %q, want %q", unanswered, want)
	}
}

// TestOpenAPIHasTheAuditActions: a client can filter the audit trail by every
// action that the server knows, and the records have no other.
func TestOpenAPIHasTheAuditActions(t *testing.T) {
	var want []string
	for _, action := range audit.Actions() {
		want = append(want, string(action))
	}
	if got := openapi.Values(openapi.API(t).Schemas["AuditRecord"], "action"); !slices.Equal(got, want) {
		t.Errorf("the document has the actions\n  %q\nthe server has\n  %q", got, want)
	}
}

// TestOpenAPINamesTokensAndScopes holds the document to the tables routeScopes
// and wideningScopes, and asks the server which kind of token opens each route.
func TestOpenAPINamesTokensAndScopes(t *testing.T) {
	s := newBindingSuite(t)
	operator := s.scopedToken("platform", []string{auth.ScopeOperator}, nil)
	named := regexp.MustCompile("`(codeq:[a-z:]+)`")
	for route, o := range operationsByRoute(openapi.API(t)) {
		scopes := slices.Concat(routeScopes[route], routeScopes[route+"?allTenants=true"])
		slices.Sort(scopes)
		tokens := map[string]string{"producer": staticProducerTok, "worker": staticWorkerTok}
		if forOperators(route) {
			tokens["producer"] = operator
		}
		var want []string
		for kind, token := range tokens {
			if !strings.Contains(route, " /v1/") || !opened(s.request(route, token)) {
				continue
			}
			for _, scope := range scopes {
				want = append(want, kind+" "+scope)
			}
			if len(scopes) == 0 {
				want = append(want, kind)
			}
			if strings.Contains(route, adminPrefix) && !forOperators(route) {
				want = append(want, kind+" "+auth.ScopeAdmin)
			}
		}
		if len(want) == 0 && !opened(s.request(route, "")) {
			t.Errorf("%s: neither a token nor the lack of one opens the route", route)
		}
		var got []string
		for _, entry := range o.Security {
			for kind, scopes := range entry {
				got = append(got, strings.TrimSpace(kind+" "+strings.Join(scopes, " ")))
			}
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: the document has the tokens %q, the server %q", route, got, want)
		}

		for scope, widened := range wideningScopes {
			if widened, _, _ = strings.Cut(widened, "?"); widened == route {
				scopes = append(scopes, scope)
			}
		}
		slices.Sort(scopes)
		var inText []string
		for _, match := range named.FindAllStringSubmatch(o.Description, -1) {
			if match[1] != auth.ScopeAdmin { // the introduction says what it opens
				inText = append(inText, match[1])
			}
		}
		slices.Sort(inText)
		if inText = slices.Compact(inText); !slices.Equal(inText, scopes) {
			t.Errorf("%s: the description names the scopes %q, want %q", route, inText, scopes)
		}
	}
}

// TestOpenAPIHasTheFieldsOfTheTypes: the schema of an exported type has the
// fields of the type, and requires the ones that are always there. The packages of
// the handlers have the same test for their own types.
func TestOpenAPIHasTheFieldsOfTheTypes(t *testing.T) {
	openapi.API(t).CheckTypes(t, map[string]any{
		"Error":               domain.Error{},
		"Task":                domain.Task{},
		"Attempt":             domain.Attempt{},
		"DeadLetter":          domain.DeadLetter{},
		"TaskPage":            domain.TaskPage{},
		"SubmitResult":        domain.SubmitResultRequest{},
		"ArtifactUpload":      domain.ArtifactIn{},
		"Result":              domain.ResultRecord{},
		"Artifact":            domain.ArtifactOut{},
		"QueueStats":          domain.QueueStats{},
		"QueuePage":           domain.QueuePage{},
		"PriorityCount":       domain.PriorityCount{},
		"PurgedQueue":         domain.QueuePurge{},
		"RequeuedDeadLetters": domain.DLQRequeue{},
		"Topic":               queuetopic.Topic{},
		"TopicPage":           queuetopic.Page{},
		"Topic.policy":        queuetopic.Policy{}, // a request may leave more out
		"Retry":               queuetopic.Retry{},
		"PublishedMessage":    fanout.Published{},
		"MessageTask":         fanout.Copy{},
		"SubscriptionFilter":  queuetopic.Filter{},
		"TopicSubscription":   queuetopic.Subscription{},
		"SubscriptionPage":    queuetopic.SubscriptionPage{},
		"ScheduleSpec":        schedule.Spec{},
		"CatchUp":             schedule.CatchUp{},
		"Schedule":            schedule.Schedule{},
		"Schedules":           schedule.Page{},
		"ScheduleRun":         schedule.Run{},
		"AuditPage":           audit.Page{},
		"AuditRecord":         audit.Record{},
		"Readiness":           readiness.Report{},
		"ReadinessCheck":      readiness.Result{},
		"ShardLeader":         backupapp.Leader{},
		"Version":             health.Version{},
		"TaskEvent":           callback.Event{},
		"TaskEvent.task":      callback.Subject{},
	})
}

// exampleTarget returns the path and the query of an operation with the examples
// of its parameters, and with id for the object that it is about.
func exampleTarget(o *openapi.Operation, id string) string {
	path, query := strings.Replace(o.Path, "{id}", id, 1), url.Values{}
	for _, p := range o.Parameters {
		members, object := p.Example.(map[string]any)
		switch {
		case p.Example == nil:
		case p.In == "path":
			path = strings.Replace(path, "{"+p.Name+"}", fmt.Sprint(p.Example), 1)
		case p.In == "query" && object:
			for name, value := range members {
				query.Set(name, fmt.Sprint(value))
			}
		case p.In == "query":
			query.Set(p.Name, fmt.Sprint(p.Example))
		}
	}
	return path + "?" + query.Encode()
}

// TestOpenAPIParametersAreRead: the server ignores a query parameter that it does
// not know, so a name that only the document has would go unnoticed. It refuses a
// wrong value of one that it reads, which tells the two apart.
func TestOpenAPIParametersAreRead(t *testing.T) {
	s := newBindingSuite(t, true)
	// The server takes any value of these, and other tests send them.
	lenient := []string{"getTaskResult waitSeconds", "listAuditRecords actor", "listAuditRecords target"}
	refused := func(o *openapi.Operation, name string) bool {
		path, examples, _ := strings.Cut(exampleTarget(o, "no-such-id"), "?")
		query, _ := url.ParseQuery(examples)
		query.Set(name, "?")
		r := s.call(o.Method, path+"?"+query.Encode(), staticProducerTok, nil)
		return r.status == http.StatusBadRequest || r.status == http.StatusUnprocessableEntity
	}
	for _, o := range openapi.API(t).Operations {
		for _, p := range o.Parameters {
			name := p.Name
			if p.In != "query" || slices.Contains(lenient, o.ID+" "+name) || needsRaft(o) {
				continue
			}
			if p.Explode {
				name += ".?" // a member whose name is wrong
			}
			if !refused(o, name) {
				t.Errorf("%s has the parameter %s, and the server does not read it", o.ID, name)
			}
		}
	}
	s.checked.Allow("unknown")
	if refused(openapi.API(t).Find(http.MethodGet, "/v1/codeq/admin/queues"), "unknown") {
		t.Error("the server refuses a parameter that it does not know, so this test proves nothing")
	}
}

// TestOpenAPIExamplesAreAccepted sends every example of a request to the server,
// and requires that it gave every success that the document names. An operation
// that needs an object in some state gets it from the table, and so does a
// single example that needs another one.
func TestOpenAPIExamplesAreAccepted(t *testing.T) {
	const command, idle = "GENERATE_MASTER", "idle"
	refusing := newEventReceiver(t, http.StatusServiceUnavailable)
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		durable(cfg)
		cfg.ResultWebhookMaxAttempts = 1
	})
	worker := s.workerToken("local-tenant", "examples-worker", command, "SEND_INVOICE", idle)
	operator := s.scopedToken("platform", []string{auth.ScopeOperator}, nil)
	created := func() string { return s.createTask(staticProducerTok, command) }
	claimed := func() string {
		created()
		r := s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}})
		s.expect(r, http.StatusOK, "", "claim")
		id, _ := r.body[keyID].(string)
		return id
	}
	withdrawn := func() string {
		id := claimed()
		s.withdraw(id, "")
		return id
	}
	finished := func(status string) func() string {
		return func() string {
			id := claimed()
			result := map[string]any{keyStatus: status, keyResult: okResult, "error": "failed"}
			s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/result", worker, result), http.StatusOK, "", "result")
			return id
		}
	}
	unheard := func() string {
		r := s.call(http.MethodPost, pathTasks, staticProducerTok, map[string]any{keyCommand: idle, keyPayload: 1, keyWebhook: refusing.url})
		s.expect(r, http.StatusAccepted, "", "create a task with a webhook")
		id, _ := r.body[keyID].(string)
		s.withdraw(id, "")
		return s.givenUp(staticProducerTok, id)
	}
	stored := func(path string, body any) func() string {
		return func() string {
			if r := s.call(http.MethodPut, path, staticProducerTok, body); r.status >= http.StatusMultipleChoices {
				t.Errorf("put %s: %d %s", path, r.status, r.raw)
			}
			return ""
		}
	}
	topic := stored(topicPath("payments-events"), topicBody(1))
	subscribed := func() string {
		topic()
		return stored(subscriptionPath("payments-events", "billing"), topicBody(1))()
	}
	before := map[string]func() string{
		"claimTask": created, "claimTasks": created, "getTask": created, "cancelTask": created, "deleteTask": created,
		"heartbeatTask": claimed, "reportProgress": claimed, "submitResult": claimed, "submitResult cancelled": withdrawn,
		"nackTask": claimed, "deferTask": claimed, "abandonTask": claimed,
		"putTopicSubscription": topic, "getTopicSubscription": subscribed, "listTopicSubscriptions": subscribed,
		"deleteTopicSubscription": subscribed, "publishMessage": subscribed,
		"getTaskResult": finished(statusCompleted), "requeueTask": finished("FAILED"),
		"getTopic":          topic,
		"getSchedule":       stored(schedulePath("nightly-sync"), scheduleBody("examples")),
		"runSchedule":       stored(schedulePath("nightly-sync"), scheduleBody("examples")),
		"redeliverCallback": unheard,
	}
	// A server without Raft leads nothing and has no members. The test of the Raft
	// readiness has the answer of a leader.
	leaderOnly := func(o *openapi.Operation) bool { return o.ID == "getRaftReadiness" || needsRaft(o) }

	d := openapi.API(t)
	for _, o := range d.Operations {
		if leaderOnly(o) {
			continue
		}
		token := staticProducerTok
		if len(o.Security) == 0 {
			token = ""
		} else if _, forWorkers := o.Security[0]["worker"]; forWorkers {
			token = worker
		} else if slices.Equal(o.Security[0]["producer"], []string{auth.ScopeOperator}) {
			token = operator
		}
		bodies := map[string]any{"no body": nil}
		if o.Request != nil {
			bodies = o.Request.Examples
		}
		for _, name := range slices.Sorted(maps.Keys(bodies)) {
			prepare, id := before[o.ID+" "+name], ""
			if prepare == nil {
				prepare = before[o.ID]
			}
			if prepare != nil {
				id = prepare()
			}
			if r := s.call(o.Method, exampleTarget(o, id), token, bodies[name]); r.status >= http.StatusMultipleChoices {
				t.Errorf("%s with the example %q: %d %s", o.ID, name, r.status, r.raw)
			}
		}
	}
	from := []string{idle}
	s.expect(s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: from}), http.StatusNoContent, "", "claim from an empty queue")
	s.expect(s.call(http.MethodPost, pathClaim+"/batch", worker, map[string]any{keyCommands: from, "count": 1}), http.StatusNoContent, "", "batch claim from an empty queue")

	for _, o := range d.Operations {
		for status := range o.Responses {
			if status < http.StatusMultipleChoices && !leaderOnly(o) && !s.checked.Saw(o, status) {
				t.Errorf("%s has not answered %d, so nothing holds that answer to the document: add the request to this test", o.ID, status)
			}
		}
	}
}

// withField returns copies of a JSON value, each of which has the field in
// another one of its objects.
func withField(value any, field string) []any {
	var copies []any
	switch v := value.(type) {
	case map[string]any:
		extended := maps.Clone(v)
		extended[field] = "x"
		copies = append(copies, extended)
		for name, member := range v {
			for _, changed := range withField(member, field) {
				extended := maps.Clone(v)
				extended[name] = changed
				copies = append(copies, extended)
			}
		}
	case []any:
		for i, item := range v {
			for _, changed := range withField(item, field) {
				extended := slices.Clone(v)
				extended[i] = changed
				copies = append(copies, extended)
			}
		}
	}
	return copies
}

// TestOpenAPISaysWhereABodyIsNeeded: the server refuses a request without a body
// exactly where the document requires one.
func TestOpenAPISaysWhereABodyIsNeeded(t *testing.T) {
	s := newBindingSuite(t, true)
	worker := s.workerToken("local-tenant", "terse-worker", "GENERATE_MASTER")
	for _, o := range openapi.API(t).Operations {
		if o.Request == nil || needsRaft(o) {
			continue
		}
		token := staticProducerTok
		if _, forWorkers := o.Security[0]["worker"]; forWorkers {
			token = worker
		}
		r := s.call(o.Method, exampleTarget(o, "no-such-id"), token, nil)
		if refused := r.status == http.StatusBadRequest; refused != o.Request.Required {
			t.Errorf("%s: the document requires a body: %t; the server answers a request without one with %d %s", o.ID, o.Request.Required, r.status, r.raw)
		}
	}
}

// TestOpenAPIForbidsUnknownFieldsAsTheServerDoes: the server refuses a body with
// a field that it does not know exactly where the schema of the body does, in
// the body itself and in the objects inside it.
func TestOpenAPIForbidsUnknownFieldsAsTheServerDoes(t *testing.T) {
	const unknown = "noSuchField"
	s := newBindingSuite(t, true)
	s.checked.Allow(unknown)
	worker := s.workerToken("local-tenant", "curious-worker", "GENERATE_MASTER")
	for _, o := range openapi.API(t).Operations {
		if o.Request == nil || needsRaft(o) {
			continue
		}
		token, forbidden := staticProducerTok, 0
		if _, forWorkers := o.Security[0]["worker"]; forWorkers {
			token = worker
		}
		for _, name := range slices.Sorted(maps.Keys(o.Request.Examples)) {
			for _, body := range withField(o.Request.Examples[name], unknown) {
				refused := o.Request.Schema.Validate(body) != nil
				if refused {
					forbidden++
				}
				if r := s.call(o.Method, exampleTarget(o, "no-such-id"), token, body); refused != (r.status == http.StatusBadRequest) {
					t.Errorf("%s: the schema forbids the unknown field in %v: %t; the server answers it with %d %s", o.ID, body, refused, r.status, r.raw)
				}
			}
		}
		// One example of a schedule has a catchUp, one of a topic has a retry, and
		// one of a subscription has a filter.
		strict := []string{"putSchedule", "putTopic", "putTopicSubscription"}
		if want := len(o.Request.Examples) + 1; slices.Contains(strict, o.ID) && forbidden != want {
			t.Errorf("%s forbids the unknown field in %d places, want all %d", o.ID, forbidden, want)
		}
	}
}

// TestOpenAPIWantsAPayloadWhereTheServerDoes: a create alone needs one that is not
// null, and an item of a batch does not.
func TestOpenAPIWantsAPayloadWhereTheServerDoes(t *testing.T) {
	s, d := newBindingSuite(t, true), openapi.API(t)
	const command = "GENERATE_MASTER"
	for _, task := range []map[string]any{{keyCommand: command}, {keyCommand: command, keyPayload: nil}} {
		for path, body := range map[string]any{pathTasks: task, pathTasksBatch: map[string]any{keyTasks: []any{task}}} {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			r, refusal := s.call(http.MethodPost, path, staticProducerTok, body), d.Find(http.MethodPost, path).CheckRequest(nil, raw)
			if refused := r.status >= http.StatusMultipleChoices || strings.Contains(r.raw, `"error"`); refused != (refusal != nil) {
				t.Errorf("POST %s with %s: the server answers %d %s, and the document says %v", path, raw, r.status, r.raw, refusal)
			}
		}
	}
}

// curlRequest is a request that the documentation shows as a curl command.
type curlRequest struct {
	method string
	target *url.URL
	token  string
	body   string
}

// curlRequests returns the requests to a codeQ server in a Markdown text.
func curlRequests(text string) []curlRequest {
	command := regexp.MustCompile(`(?m)^curl (?:\\\n|.)*`)
	word := regexp.MustCompile(`'[^']*'|"[^"]*"|[^\s\\]+`)
	var requests []curlRequest
	for _, line := range command.FindAllString(text, -1) {
		request, option := curlRequest{method: http.MethodGet}, ""
		for _, value := range word.FindAllString(line, -1) {
			if value[0] == '\'' || value[0] == '"' {
				value = value[1 : len(value)-1]
			}
			switch {
			case option == "-X":
				request.method = value
			case option == "-d":
				request.body = value
			case option == "-H" && strings.HasPrefix(value, "Authorization: Bearer "):
				request.token = strings.TrimPrefix(value, "Authorization: Bearer ")
			case strings.HasPrefix(value, "http://localhost:8080/"):
				request.target, _ = url.Parse(value)
			}
			option = value
		}
		if request.target != nil {
			requests = append(requests, request)
		}
	}
	return requests
}

// TestDocumentedRequestsFitOpenAPI holds the curl examples in README.md and in
// docs to the operations they call.
func TestDocumentedRequestsFitOpenAPI(t *testing.T) {
	d := openapi.API(t)
	files := []string{shipped.Path("README.md")}
	err := filepath.WalkDir(shipped.Path("docs"), func(path string, _ fs.DirEntry, err error) error {
		if strings.HasSuffix(path, ".md") {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range curlRequests(string(text)) {
			checked++
			where := fmt.Sprintf("%s: %s %s", filepath.Base(file), r.method, r.target)
			o := d.Find(r.method, r.target.Path)
			if o == nil {
				t.Errorf("%s: the document has no such operation", where)
				continue
			}
			if err := o.CheckRequest(r.target.Query(), []byte(r.body)); err != nil {
				t.Errorf("%s: %v", where, err)
			}
			if (r.token == "") != (len(o.Security) == 0) {
				t.Errorf("%s has the token %q, and the operation needs one of %v", where, r.token, o.Security)
			}
		}
	}
	if checked < 18 {
		t.Errorf("found %d requests in %d files; the test does not see them any more", checked, len(files))
	}
}
