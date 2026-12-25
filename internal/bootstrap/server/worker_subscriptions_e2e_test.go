package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The routes of the queue-ready subscriptions are deprecated (ADR 0025). They
// work as they did, and their answers and the log say that they go away.

const routeRenewSubscription = pathSubscriptions + "/:id/heartbeat"

// expectDeprecation holds the headers of an answer to the two a deprecated
// route adds, or to neither of them.
func expectDeprecation(t *testing.T, header http.Header, deprecated bool, label string) {
	t.Helper()
	since, link := "", ""
	if deprecated {
		since = "@1798156800" // 2026-12-25
		link = `<https://github.com/osvaldoandrade/codeq/blob/main/docs/worker-subscriptions.md>; rel="deprecation"; type="text/html"`
	}
	if header.Get("Deprecation") != since || header.Get("Link") != link {
		t.Errorf("%s: Deprecation %q, Link %q; want %q and %q", label, header.Get("Deprecation"), header.Get("Link"), since, link)
	}
}

// TestOnlyTheSubscriptionRoutesAreDeprecated: both routes do their work, every
// answer they give has the headers, whatever refuses the request, and no answer
// of another route has them.
func TestOnlyTheSubscriptionRoutesAreDeprecated(t *testing.T) {
	s := newBindingSuite(t)
	hook := newHookReceiver(t)
	created := s.call(http.MethodPost, pathSubscriptions, staticWorkerTok, map[string]any{"callbackUrl": hook.url, claimEventTypes: []string{"render"}})
	s.expect(created, http.StatusOK, "", "subscribe")
	expectDeprecation(t, created.header, true, "subscribe")
	id, _ := created.body["subscriptionId"].(string)
	renewed := s.call(http.MethodPost, pathSubscriptions+"/"+id+"/heartbeat", staticWorkerTok, nil)
	s.expect(renewed, http.StatusOK, "", "renew")
	expectDeprecation(t, renewed.header, true, "renew")
	if s.createTask(staticProducerTok, "render"); hook.hits.Load() != 1 {
		t.Errorf("a task became ready and the subscription was called %d times, want once", hook.hits.Load())
	}

	refusals := s.routeRefusals(s.contractTasks())
	bound := s.bindingToken(policySubscribe, tenantConveste, bindingTopic, "pod-1", nil)
	tooLarge := sized(t, maxControlBodyBytes+1, func(pad string) any { return map[string]any{"callbackUrl": pad} })
	for route, path := range map[string]string{pathSubscriptions: pathSubscriptions, routeRenewSubscription: pathSubscriptions + "/" + id + "/heartbeat"} {
		key := http.MethodPost + " " + route
		refusals[key] = append(refusals[key],
			refusal{name: "without a token", path: path, code: domain.ErrUnauthorized},
			refusal{name: "without the scope", path: path, token: s.scopelessWorkerToken(), code: domain.ErrForbidden},
			refusal{name: "with a binding-scoped token", path: path, token: bound, code: domain.ErrRouteNotAllowed},
			refusal{name: "body over the limit", path: path, token: staticWorkerTok, body: tooLarge, code: domain.ErrPayloadTooLarge})
	}
	marked := 0
	s.app.Readiness.SetDraining(true)
	for _, route := range s.engine.Routes() {
		key := route.Method + " " + route.Path
		deprecated := route.Path == pathSubscriptions || route.Path == routeRenewSubscription
		if routesWithoutErrors[key] {
			expectDeprecation(t, s.call(route.Method, route.Path, "", nil).header, false, key)
		}
		for _, tc := range refusals[key] {
			r := s.call(route.Method, tc.path, tc.token, tc.body)
			s.expect(r, apierror.Status(tc.code.Code), tc.code.Code, key+", "+tc.name)
			expectDeprecation(t, r.header, deprecated, key+", "+tc.name)
			if deprecated {
				marked++
			}
		}
	}
	if marked < 12 {
		t.Errorf("only %d refusals of the two routes were looked at", marked)
	}
}

// TestASubscriptionThatIsNotWrittenIsDeprecatedToo: the two routes are not
// forwarded to the leader, so the node that cannot write answers by itself.
func TestASubscriptionThatIsNotWrittenIsDeprecatedToo(t *testing.T) {
	app := newReplicatedApp(t)
	for _, route := range []string{pathSubscriptions, routeRenewSubscription} {
		for status, err := range map[int]error{
			http.StatusServiceUnavailable:  &raft.ApplyError{Code: domain.ErrLeaderUnavailable, Cause: raft.ErrNotLeader},
			http.StatusGatewayTimeout:      &raft.ApplyError{Code: domain.ErrOutcomeUnknown, Cause: raft.ErrNotLeader},
			http.StatusInternalServerError: os.ErrInvalid,
		} {
			*app.raft = failingRaft{err: err}
			rec := app.send(t, http.MethodPost, app.writes[http.MethodPost+" "+route])
			if rec.Code != status {
				t.Errorf("%s: %d %s, want %d", route, rec.Code, rec.Body, status)
			}
			expectDeprecation(t, rec.Header(), true, route)
		}
	}
}

// TestTheDeprecationLinksToAPageOfTheRepository: clients show the address to
// people, so it has to lead somewhere.
func TestTheDeprecationLinksToAPageOfTheRepository(t *testing.T) {
	path, ok := strings.CutPrefix(workerSubscriptionsPage, "https://github.com/osvaldoandrade/codeq/blob/main/")
	if !ok {
		t.Fatalf("%s is no file of the repository", workerSubscriptionsPage)
	}
	if _, err := os.Stat(shipped.Path(path)); err != nil {
		t.Error(err)
	}
}

// TestTheFirstSubscriptionIsLogged: the server warns when the first worker uses
// one of the routes, and not again. A request that is refused for its token is no
// use. The line has nothing of the token, the subscription or its callback.
func TestTheFirstSubscriptionIsLogged(t *testing.T) {
	var log bytes.Buffer
	s := newBindingSuiteWith(t, func(*config.Config) {}, func(app *Application) { app.Logger = slog.New(slog.NewJSONHandler(&log, nil)) })
	warnings := func() (lines []string) {
		for line := range strings.Lines(log.String()) {
			if strings.Contains(line, `"codeq_deprecated_route"`) {
				lines = append(lines, line)
			}
		}
		return lines
	}
	body := map[string]any{"callbackUrl": "https://worker.example.com/hook"}
	s.expect(s.call(http.MethodPost, pathSubscriptions, "", body), http.StatusUnauthorized, "", "without a token")
	s.expect(s.call(http.MethodPost, pathSubscriptions, s.scopelessWorkerToken(), body), http.StatusForbidden, "", "without the scope")
	if got := warnings(); len(got) != 0 {
		t.Fatalf("refused requests are logged as a use: %q", got)
	}

	id := s.subscribeE2E(staticWorkerTok, "https://worker.example.com/hook", "render")
	s.expect(s.call(http.MethodPost, pathSubscriptions+"/"+id+"/heartbeat", staticWorkerTok, nil), http.StatusOK, "", "renew")
	s.subscribeE2E(staticWorkerTok, "https://worker.example.com/hook", "render")
	got := warnings()
	if len(got) != 1 {
		t.Fatalf("logged %q, want one line", got)
	}
	var line struct{ Level, Msg, Method, Route, RequestID string }
	if err := json.Unmarshal([]byte(got[0]), &line); err != nil {
		t.Fatal(err)
	}
	if line.Level != "WARN" || line.Method != http.MethodPost || line.Route != pathSubscriptions || line.RequestID == "" {
		t.Errorf("logged %s, want a warning about the first request", got[0])
	}
	for _, want := range []string{"deprecated", "v0.9.0", "waitSeconds", "worker stream", workerSubscriptionsPage} {
		if !strings.Contains(line.Msg, want) {
			t.Errorf("the warning does not mention %q: %s", want, line.Msg)
		}
	}
	for _, private := range []string{"worker.example.com", "render", id, staticWorkerTok, "codecloud-worker", "local-tenant"} {
		if strings.Contains(got[0], private) {
			t.Errorf("the line has %q of the request: %s", private, got[0])
		}
	}
}
