package middleware

import (
	"net/http/httptest"
	"testing"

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
