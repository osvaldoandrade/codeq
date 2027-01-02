package contract

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
)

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

// needsRaft reports whether a server without Raft refuses every request for an
// operation. These are the ones about the members of a cluster, and
// internal/server/http/cluster has the tests that skip them here.
func needsRaft(o *openapi.Operation) bool {
	return strings.HasPrefix(o.Path, "/v1/codeq/admin/cluster/") && o.Path != "/v1/codeq/admin/cluster/backup"
}

// TestOpenAPINamesTokensAndScopes holds the document to the tables routeScopes
// and wideningScopes, and asks the server which kind of token opens each route.
func TestOpenAPINamesTokensAndScopes(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	operator := s.ScopedToken("platform", []string{"codeq:operator"}, nil)
	named := regexp.MustCompile("`(codeq:[a-z:]+)`")
	for route, o := range operationsByRoute(openapi.API(t)) {
		scopes := slices.Concat(suite.RouteScopes[route], suite.RouteScopes[route+"?allTenants=true"])
		slices.Sort(scopes)
		tokens := map[string]string{"producer": suite.StaticProducer, "worker": suite.StaticWorker}
		if suite.ForOperators(route) {
			tokens["producer"] = operator
		}
		var want []string
		for kind, token := range tokens {
			if !strings.Contains(route, " /v1/") || !suite.Opened(s.Request(route, token)) {
				continue
			}
			for _, scope := range scopes {
				want = append(want, kind+" "+scope)
			}
			if len(scopes) == 0 {
				want = append(want, kind)
			}
			if strings.Contains(route, "/v1/codeq/admin/") && !suite.ForOperators(route) {
				want = append(want, kind+" codeq:admin")
			}
		}
		if len(want) == 0 && !suite.Opened(s.Request(route, "")) {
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

		for scope, widened := range suite.WideningScopes {
			if widened, _, _ = strings.Cut(widened, "?"); widened == route {
				scopes = append(scopes, scope)
			}
		}
		slices.Sort(scopes)
		var inText []string
		for _, match := range named.FindAllStringSubmatch(o.Description, -1) {
			if match[1] != "codeq:admin" { // the introduction says what it opens
				inText = append(inText, match[1])
			}
		}
		slices.Sort(inText)
		if inText = slices.Compact(inText); !slices.Equal(inText, scopes) {
			t.Errorf("%s: the description names the scopes %q, want %q", route, inText, scopes)
		}
	}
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

// TestOpenAPIExamplesAreAccepted sends every example of a request to the server,
// and requires that it gave every success that the document names. An operation
// that needs an object in some state gets it from the table, and so does a
// single example that needs another one.
func TestOpenAPIExamplesAreAccepted(t *testing.T) {
	t.Parallel()
	const command, idle = "GENERATE_MASTER", "idle"
	refusing := suite.NewEventReceiver(t, http.StatusServiceUnavailable)
	s := suite.With(t, func(cfg *node.Settings) {
		suite.Durable(cfg)
		cfg.ResultWebhookMaxAttempts = 1
	})
	worker := s.WorkerToken("local-tenant", "examples-worker", command, "SEND_INVOICE", idle)
	operator := s.ScopedToken("platform", []string{"codeq:operator"}, nil)
	created := func() string { return s.CreateTask(suite.StaticProducer, command) }
	claimed := func() string {
		created()
		r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}})
		s.Expect(r, http.StatusOK, "", "claim")
		id, _ := r.Body["id"].(string)
		return id
	}
	withdrawn := func() string {
		id := claimed()
		s.Withdraw(id, "")
		return id
	}
	finished := func(status string) func() string {
		return func() string {
			id := claimed()
			result := map[string]any{"status": status, "result": suite.OkResult, "error": "failed"}
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", worker, result), http.StatusOK, "", "result")
			return id
		}
	}
	unheard := func() string {
		r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{"command": idle, "payload": 1, "webhook": refusing.URL})
		s.Expect(r, http.StatusAccepted, "", "create a task with a webhook")
		id, _ := r.Body["id"].(string)
		s.Withdraw(id, "")
		return s.GivenUp(suite.StaticProducer, id)
	}
	stored := func(path string, body any) func() string {
		return func() string {
			if r := s.Call(http.MethodPut, path, suite.StaticProducer, body); r.Status >= http.StatusMultipleChoices {
				t.Errorf("put %s: %d %s", path, r.Status, r.Raw)
			}
			return ""
		}
	}
	topic := stored(suite.TopicPath("payments-events"), suite.TopicBody(1))
	subscribed := func() string {
		topic()
		return stored(suite.SubscriptionPath("payments-events", "billing"), suite.TopicBody(1))()
	}
	before := map[string]func() string{
		"claimTask": created, "claimTasks": created, "getTask": created, "cancelTask": created, "deleteTask": created,
		"heartbeatTask": claimed, "reportProgress": claimed, "submitResult": claimed, "submitResult cancelled": withdrawn,
		"nackTask": claimed, "deferTask": claimed, "abandonTask": claimed,
		"putTopicSubscription": topic, "getTopicSubscription": subscribed, "listTopicSubscriptions": subscribed,
		"deleteTopicSubscription": subscribed, "publishMessage": subscribed,
		"getTaskResult": finished("COMPLETED"), "requeueTask": finished("FAILED"),
		"getTopic":          topic,
		"getSchedule":       stored(suite.SchedulePath("nightly-sync"), suite.ScheduleBody("examples")),
		"runSchedule":       stored(suite.SchedulePath("nightly-sync"), suite.ScheduleBody("examples")),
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
		token := suite.StaticProducer
		if len(o.Security) == 0 {
			token = ""
		} else if _, forWorkers := o.Security[0]["worker"]; forWorkers {
			token = worker
		} else if slices.Equal(o.Security[0]["producer"], []string{"codeq:operator"}) {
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
			if r := s.Call(o.Method, exampleTarget(o, id), token, bodies[name]); r.Status >= http.StatusMultipleChoices {
				t.Errorf("%s with the example %q: %d %s", o.ID, name, r.Status, r.Raw)
			}
		}
	}
	from := []string{idle}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": from}), http.StatusNoContent, "", "claim from an empty queue")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim/batch", worker, map[string]any{"commands": from, "count": 1}), http.StatusNoContent, "", "batch claim from an empty queue")

	for _, o := range d.Operations {
		for status := range o.Responses {
			if status < http.StatusMultipleChoices && !leaderOnly(o) && !s.Node.Saw(o, status) {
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
	t.Parallel()
	s := suite.New(t, true)
	worker := s.WorkerToken("local-tenant", "terse-worker", "GENERATE_MASTER")
	for _, o := range openapi.API(t).Operations {
		if o.Request == nil || needsRaft(o) {
			continue
		}
		token := suite.StaticProducer
		if _, forWorkers := o.Security[0]["worker"]; forWorkers {
			token = worker
		}
		r := s.Call(o.Method, exampleTarget(o, "no-such-id"), token, nil)
		if refused := r.Status == http.StatusBadRequest; refused != o.Request.Required {
			t.Errorf("%s: the document requires a body: %t; the server answers a request without one with %d %s", o.ID, o.Request.Required, r.Status, r.Raw)
		}
	}
}

// TestOpenAPIForbidsUnknownFieldsAsTheServerDoes: the server refuses a body with
// a field that it does not know exactly where the schema of the body does, in
// the body itself and in the objects inside it.
func TestOpenAPIForbidsUnknownFieldsAsTheServerDoes(t *testing.T) {
	t.Parallel()
	const unknown = "noSuchField"
	s := suite.New(t, true)
	s.Node.Allow(unknown)
	worker := s.WorkerToken("local-tenant", "curious-worker", "GENERATE_MASTER")
	for _, o := range openapi.API(t).Operations {
		if o.Request == nil || needsRaft(o) {
			continue
		}
		token, forbidden := suite.StaticProducer, 0
		if _, forWorkers := o.Security[0]["worker"]; forWorkers {
			token = worker
		}
		for _, name := range slices.Sorted(maps.Keys(o.Request.Examples)) {
			for _, body := range withField(o.Request.Examples[name], unknown) {
				refused := o.Request.Schema.Validate(body) != nil
				if refused {
					forbidden++
				}
				if r := s.Call(o.Method, exampleTarget(o, "no-such-id"), token, body); refused != (r.Status == http.StatusBadRequest) {
					t.Errorf("%s: the schema forbids the unknown field in %v: %t; the server answers it with %d %s", o.ID, body, refused, r.Status, r.Raw)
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
	t.Parallel()
	s, d := suite.New(t, true), openapi.API(t)
	const command = "GENERATE_MASTER"
	for _, task := range []map[string]any{{"command": command}, {"command": command, "payload": nil}} {
		for path, body := range map[string]any{"/v1/codeq/tasks": task, "/v1/codeq/tasks/batch": map[string]any{"tasks": []any{task}}} {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			r, refusal := s.Call(http.MethodPost, path, suite.StaticProducer, body), d.Find(http.MethodPost, path).CheckRequest(nil, raw)
			if refused := r.Status >= http.StatusMultipleChoices || strings.Contains(r.Raw, `"error"`); refused != (refusal != nil) {
				t.Errorf("POST %s with %s: the server answers %d %s, and the document says %v", path, raw, r.Status, r.Raw, refusal)
			}
		}
	}
}
