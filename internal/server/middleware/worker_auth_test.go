package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// asWorker sends one request through the worker authentication and returns the
// answer and the claims the handler would work with, nil when it was refused.
func asWorker(t *testing.T, worker, producer auth.Validator, promote bool) (*httptest.ResponseRecorder, *auth.Claims) {
	t.Helper()
	cfg := &config.Config{AllowProducerAsWorker: promote, WorkerAudience: testWorkerAudience}
	var claims *auth.Claims
	rec := runAuth(t, func(c *gin.Context) {
		WorkerAuthMiddleware(worker, producer, cfg)(c)
		if !c.IsAborted() {
			claims, _ = GetWorkerClaims(c)
		}
	}, bearerX)
	return rec, claims
}

// apiKey is a token of the producer validator with scopes and event types.
func apiKey(scopes, eventTypes []string) *auth.Claims {
	return &auth.Claims{Subject: "api-key-1", Scopes: scopes, EventTypes: eventTypes, Raw: map[string]any{testClaimTID: mwTenant}}
}

// TestAnyTokenWithWorkerScopesAndAGrantIsAWorker is ADR 0018 rule 6: the
// worker validator refuses the token and the producer validator accepts it.
// What the token carries decides, and it works with that and nothing more.
func TestAnyTokenWithWorkerScopesAndAGrantIsAWorker(t *testing.T) {
	const command = "render"
	noWorker := errValidator{err: errLeakyRefusal}
	for name, tc := range map[string]struct {
		claims  *auth.Claims
		refusal *domain.Error
	}{
		"worker scopes and a grant": {claims: apiKey([]string{auth.ScopeClaim, auth.ScopeResult}, []string{command})},
		"an administrator that may work too": {
			claims: apiKey([]string{auth.ScopeAdmin, auth.ScopeClaim}, []string{"*"}),
		},
		"a blank entry next to a command": {claims: apiKey([]string{auth.ScopeClaim}, []string{" ", command})},

		"a producer":                    {claims: apiKey(nil, nil), refusal: errMissingEventTypes},
		"no grant":                      {claims: apiKey([]string{auth.ScopeClaim}, nil), refusal: errMissingEventTypes},
		"a grant of blank entries":      {claims: apiKey([]string{auth.ScopeClaim}, []string{"", " \t"}), refusal: errMissingEventTypes},
		"no scope":                      {claims: apiKey(nil, []string{command}), refusal: errMissingScope},
		"an administrator with a grant": {claims: apiKey([]string{auth.ScopeAdmin}, []string{"*"}), refusal: errNoWorkerScope},
	} {
		t.Run(name, func(t *testing.T) {
			rec, got := asWorker(t, noWorker, fakeValidator{"x": tc.claims}, false)
			if tc.refusal != nil {
				expectRefusal(t, rec, tc.refusal)
				return
			}
			if got != tc.claims {
				t.Fatalf("status %d, works with %+v, want its own claims %+v (%s)", rec.Code, got, tc.claims, rec.Body)
			}
		})
	}
}

// TestABlankGrantReadsLikeNoGrant: the routes that take a worker or a producer
// ask the grant which one a token is. A blank grant makes nobody a worker, as
// no grant does not, and the producer validator decides.
func TestABlankGrantReadsLikeNoGrant(t *testing.T) {
	refused := errValidator{err: errLeakyRefusal}
	for name, tc := range map[string]struct {
		eventTypes []string
		worker     bool
	}{
		"no grant":                        {nil, false},
		"a grant of blank entries":        {[]string{"", " "}, false},
		"a command":                       {[]string{"render"}, true},
		"a blank entry next to a command": {[]string{" ", "render"}, true},
	} {
		token := fakeValidator{"x": apiKey([]string{auth.ScopeClaim}, tc.eventTypes)}
		as := func(producer auth.Validator) (*httptest.ResponseRecorder, any) {
			var kind any
			rec := runAuth(t, func(c *gin.Context) {
				AnyAuthMiddleware(token, producer, &config.Config{})(c)
				kind, _ = c.Get("authType")
			}, bearerX)
			return rec, kind
		}
		if tc.worker {
			if rec, kind := as(refused); kind != "worker" {
				t.Errorf("%s: %d as %v, want a worker (%s)", name, rec.Code, kind, rec.Body)
			}
			continue
		}
		rec, kind := as(refused)
		expectRefusal(t, rec, errInvalidToken)
		if kind != nil {
			t.Errorf("%s: goes on as %v", name, kind)
		}
		if rec, kind := as(token); kind != "producer" {
			t.Errorf("%s, accepted by both validators: %d as %v, want a producer (%s)", name, rec.Code, kind, rec.Body)
		}
	}
}

// TestAWorkerTokenNamesItsSubject: over HTTP the subject is the worker, so the
// worker routes take no token without one, whichever way it got there.
func TestAWorkerTokenNamesItsSubject(t *testing.T) {
	refused := errValidator{err: errLeakyRefusal}
	for _, subject := range []string{"", "  ", "\t"} {
		worker, producer := apiKey([]string{auth.ScopeClaim}, []string{"*"}), apiKey(nil, nil)
		worker.Subject, producer.Subject = subject, subject
		for name, tc := range map[string]struct {
			worker, producer auth.Validator
			promote          bool
		}{
			"the worker validator accepts it":      {worker: fakeValidator{"x": worker}},
			"the producer validator accepts it":    {worker: refused, producer: fakeValidator{"x": worker}},
			"allowProducerAsWorker, a producer":    {worker: refused, producer: fakeValidator{"x": producer}, promote: true},
			"allowProducerAsWorker, a worker":      {worker: refused, producer: fakeValidator{"x": worker}, promote: true},
			"both validators, and the setting too": {worker: fakeValidator{"x": worker}, producer: fakeValidator{"x": worker}, promote: true},
		} {
			t.Run(name, func(t *testing.T) {
				rec, claims := asWorker(t, tc.worker, tc.producer, tc.promote)
				expectRefusal(t, rec, errMissingSubject)
				if claims != nil {
					t.Fatalf("subject %q works with %+v", subject, claims)
				}
			})
		}
	}
	// A binding-scoped token is judged by its own contract, which asks for a
	// subject too.
	nameless := testBindingClaims(authclaims.PolicySubscribe, "render")
	nameless.Subject = ""
	rec, _ := asWorker(t, fakeValidator{"x": nameless}, nil, false)
	expectRefusal(t, rec, domain.ErrBindingScopeDenied)
}

// TestEitherValidatorLeadsToTheSameAnswer: which validator accepted a token is
// a matter of its audience. It changes neither what the token may do nor the
// code it is refused with.
func TestEitherValidatorLeadsToTheSameAnswer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	claimAs := func(worker, producer auth.Validator) (int, string) {
		engine := gin.New()
		engine.POST(routeTasksClaim, WorkerAuthMiddleware(worker, producer, &config.Config{}), RequireWorkerScope(auth.ScopeClaim), func(c *gin.Context) { c.Status(http.StatusNoContent) })
		req := httptest.NewRequest(http.MethodPost, routeTasksClaim, http.NoBody)
		req.Header.Set("Authorization", bearerX)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		var body domain.Error
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body.Code
	}
	refused := errValidator{err: errLeakyRefusal}
	grant := []string{"render"}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		status int
	}{
		"nothing":                        {apiKey(nil, nil), http.StatusUnauthorized},
		"worker scopes without a grant":  {apiKey([]string{auth.ScopeClaim}, nil), http.StatusUnauthorized},
		"worker scopes and blank grants": {apiKey([]string{auth.ScopeClaim}, []string{"", " "}), http.StatusUnauthorized},
		"a blank grant and a command":    {apiKey([]string{auth.ScopeClaim}, []string{" ", "render"}), http.StatusNoContent},
		"a grant without a scope":        {apiKey(nil, grant), http.StatusUnauthorized},
		"a grant and an unrelated scope": {apiKey([]string{auth.ScopeSchedulesManage}, grant), http.StatusForbidden},
		"a grant and another operation":  {apiKey([]string{auth.ScopeNack}, grant), http.StatusForbidden},
		"a grant and the scope":          {apiKey([]string{auth.ScopeClaim}, grant), http.StatusNoContent},
		"a topic controller":             {apiKey([]string{auth.ScopeTopicsManage}, nil), http.StatusForbidden},
	} {
		fromWorker, workerCode := claimAs(fakeValidator{"x": tc.claims}, refused)
		fromProducer, producerCode := claimAs(refused, fakeValidator{"x": tc.claims})
		if fromWorker != tc.status || fromProducer != tc.status || workerCode != producerCode {
			t.Errorf("%s: %d %s from the worker validator and %d %s from the producer's, want %d from both", name, fromWorker, workerCode, fromProducer, producerCode, tc.status)
		}
	}
}

// TestAllowProducerAsWorkerKeepsWorking: with the deprecated setting on, every
// token of the producer validator has all the worker scopes and the wildcard,
// as before, and a token that was a worker without it loses nothing.
func TestAllowProducerAsWorkerKeepsWorking(t *testing.T) {
	all := strings.Fields(bindingWorkerScopes + " codeq:subscribe")
	noWorker := errValidator{err: errLeakyRefusal}
	for name, tc := range map[string]struct {
		claims     *auth.Claims
		eventTypes []string
	}{
		"a producer":                         {apiKey(nil, nil), []string{"*"}},
		"an administrator":                   {apiKey([]string{auth.ScopeAdmin}, nil), []string{"*"}},
		"a producer of a reserved command":   {apiKey(nil, []string{"cf-logs"}), []string{"*"}},
		"a worker with one scope":            {apiKey([]string{auth.ScopeClaim}, []string{"render"}), []string{"*", "render"}},
		"a worker with a reserved command":   {apiKey(all, []string{"cf-logs"}), []string{"*", "cf-logs"}},
		"a worker scope without any command": {apiKey(all, nil), []string{"*"}},
	} {
		t.Run(name, func(t *testing.T) {
			rec, got := asWorker(t, noWorker, fakeValidator{"x": tc.claims}, true)
			if got == nil {
				t.Fatalf("refused: %d %s", rec.Code, rec.Body)
			}
			scopes := slices.Sorted(slices.Values(got.Scopes))
			if !slices.Equal(scopes, slices.Sorted(slices.Values(all))) || !slices.Equal(got.EventTypes, tc.eventTypes) || got.Subject != "api-key-1" {
				t.Fatalf("%s works with %q for %q, want every worker scope for %q", got.Subject, got.Scopes, got.EventTypes, tc.eventTypes)
			}
		})
	}
}

// TestTokensWithAContractOfTheirOwnAreNoWorkers: the topic controller and a
// binding-scoped token stay off the worker routes whatever else they carry,
// with the setting on or off.
func TestTokensWithAContractOfTheirOwnAreNoWorkers(t *testing.T) {
	workerScopes := strings.Fields(bindingWorkerScopes)
	controller := apiKey([]string{auth.ScopeTopicsManage}, nil)
	mixed := apiKey(append(slices.Clone(workerScopes), auth.ScopeTopicsManage), []string{"*"})
	publish := testBindingClaims(authclaims.PolicyPublish, "render")
	greedy := testBindingClaims(authclaims.PolicyPublish, "render")
	greedy.Scopes = append(slices.Clone(workerScopes), authclaims.PublishScope)
	unbound := apiKey(append(slices.Clone(workerScopes), authclaims.PublishScope), []string{"*"})
	noWorker := errValidator{err: errLeakyRefusal}

	for _, promote := range []bool{false, true} {
		for name, claims := range map[string]*auth.Claims{"alone": controller, "with worker scopes and a grant": mixed} {
			t.Run("topic controller "+name, func(t *testing.T) {
				rec, _ := asWorker(t, noWorker, fakeValidator{"x": claims}, promote)
				expectRefusal(t, rec, errTopicController)
				// The worker validator accepting it changes nothing.
				rec, _ = asWorker(t, fakeValidator{"x": claims}, nil, promote)
				expectRefusal(t, rec, errTopicController)
			})
		}
		for name, claims := range map[string]*auth.Claims{
			"publish binding": publish, "publish binding with worker scopes": greedy, "publish scope without a binding": unbound,
		} {
			t.Run(name, func(t *testing.T) {
				before := deniedCount(t, "producer_promotion", "unmatched")
				rec, _ := asWorker(t, noWorker, fakeValidator{"x": claims}, promote)
				expectRefusal(t, rec, errInvalidToken)
				if after := deniedCount(t, "producer_promotion", "unmatched"); after != before+1 {
					t.Fatalf("denials counted: %v, want 1", after-before)
				}
			})
		}
	}
}

// TestAnUnavailableValidatorIsNoRefusal: a token is refused only when both
// validators could look at it. One that a validator accepted as a worker's
// works whatever the other one says.
func TestAnUnavailableValidatorIsNoRefusal(t *testing.T) {
	down, refused := errValidator{err: unavailable(3 * time.Second)}, errValidator{err: errLeakyRefusal}
	worker := fakeValidator{"x": apiKey([]string{auth.ScopeClaim}, []string{"*"})}
	producer := fakeValidator{"x": apiKey(nil, nil)}
	for name, tc := range map[string]struct {
		worker, producer auth.Validator
		status           int
	}{
		"the producer validator could not decide":                 {refused, down, http.StatusServiceUnavailable},
		"the worker validator could not, a producer's token":      {down, producer, http.StatusServiceUnavailable},
		"the worker validator could not, a worker's token":        {down, worker, http.StatusOK},
		"the producer validator could not, a worker's token":      {worker, down, http.StatusOK},
		"neither accepted it":                                     {refused, refused, http.StatusUnauthorized},
		"no producer validator, and the worker's could not":       {down, nil, http.StatusServiceUnavailable},
		"no producer validator, and the worker's refused it":      {refused, nil, http.StatusUnauthorized},
		"a producer validator that returns no claims":             {refused, fakeValidator{"x": nil}, http.StatusUnauthorized},
		"a worker token without its grant, for both validators":   {producer, producer, http.StatusUnauthorized},
		"no grant for the worker validator, one for the producer": {producer, worker, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			rec, claims := asWorker(t, tc.worker, tc.producer, false)
			if rec.Code != tc.status || (claims != nil) != (tc.status == http.StatusOK) {
				t.Fatalf("status %d with claims %+v, want %d (%s)", rec.Code, claims, tc.status, rec.Body)
			}
			if got := rec.Header().Get("Retry-After"); (got != "") != (tc.status == http.StatusServiceUnavailable) {
				t.Fatalf("Retry-After %q with status %d", got, rec.Code)
			}
		})
	}
}
