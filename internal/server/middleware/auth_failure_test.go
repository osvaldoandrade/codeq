package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// errLeakyRefusal mimics a validator error carrying internals that must never
// reach a response body.
var errLeakyRefusal = fmt.Errorf("%w: failed to fetch JWKS: dial tcp http://tikti.codecloud-identity.svc/v1/.well-known/jwks.json: invalid issuer: https://issuer.internal", auth.ErrInvalidToken)

const bearerX = "Bearer x"

var leakMarkers = []string{"tikti", "well-known", "iss" + "uer", "dial"}

type errValidator struct{ err error }

func (v errValidator) Validate(string) (*auth.Claims, error) { return nil, v.err }

func unavailable(retry time.Duration) error {
	return fmt.Errorf("multi auth: %w", errors.Join(errLeakyRefusal, &auth.UnavailableError{RetryAfter: retry}))
}

func runAuth(t *testing.T, handler gin.HandlerFunc, header string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/codeq/tasks", nil)
	if header != "" {
		c.Request.Header.Set("Authorization", header)
	}
	handler(c)
	return rec
}

// expectRefusal holds an answer to the status, the code and the message of one
// of the fixed refusals.
func expectRefusal(t *testing.T, rec *httptest.ResponseRecorder, want *domain.Error) {
	t.Helper()
	body, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != apierror.Status(want.Code) || rec.Body.String() != string(body) {
		t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body.String(), apierror.Status(want.Code), body)
	}
}

func TestAuthFailuresUseFixedBodiesAndDistinctStatuses(t *testing.T) {
	cfg := &config.Config{Env: "prod"}
	refused := errValidator{err: errLeakyRefusal}
	down := errValidator{err: unavailable(12300 * time.Millisecond)}
	// Two tokens that are no worker's: one whose eventTypes name nothing, and one
	// without the claim that names no worker scope.
	noGrant := fakeValidator{"x": &auth.Claims{Subject: "w", Scopes: []string{auth.ScopeClaim}, EventTypes: []string{}}}
	noWorkerScope := fakeValidator{"x": &auth.Claims{Subject: "w", Scopes: []string{auth.ScopeAdmin}}}

	cases := []struct {
		name       string
		handler    gin.HandlerFunc
		header     string
		wantStatus int
		want       *domain.Error
		wantRetry  string
	}{
		{"producer refusal", AuthMiddleware(refused, cfg), bearerX, http.StatusUnauthorized, errInvalidToken, ""},
		{"producer missing header", AuthMiddleware(refused, cfg), "", http.StatusUnauthorized, errMissingAuthorization, ""},
		{"producer bad scheme", AuthMiddleware(refused, cfg), "Basic x", http.StatusUnauthorized, errInvalidAuthorization, ""},
		{"producer unavailable", AuthMiddleware(down, cfg), bearerX, http.StatusServiceUnavailable, domain.ErrAuthUnavailable, "13"},
		{"worker refusal", WorkerAuthMiddleware(refused, refused), bearerX, http.StatusUnauthorized, errInvalidToken, ""},
		{"worker unavailable", WorkerAuthMiddleware(down, refused), bearerX, http.StatusServiceUnavailable, domain.ErrAuthUnavailable, "13"},
		{"worker, the producer validator unavailable", WorkerAuthMiddleware(refused, down), bearerX, http.StatusServiceUnavailable, domain.ErrAuthUnavailable, "13"},
		{"any refusal", AnyAuthMiddleware(refused, refused, cfg), bearerX, http.StatusUnauthorized, errInvalidToken, ""},
		{"any producer unavailable", AnyAuthMiddleware(refused, down, cfg), bearerX, http.StatusServiceUnavailable, domain.ErrAuthUnavailable, "13"},
		{"any worker unavailable", AnyAuthMiddleware(down, nil, cfg), bearerX, http.StatusServiceUnavailable, domain.ErrAuthUnavailable, "13"},
		{"any, no grant", AnyAuthMiddleware(noGrant, refused, cfg), bearerX, http.StatusForbidden, errNoCommands, ""},
		{"any, no worker scope", AnyAuthMiddleware(noWorkerScope, refused, cfg), bearerX, http.StatusForbidden, errNoWorkerScope, ""},
		{"worker, no grant", WorkerAuthMiddleware(noGrant, refused), bearerX, http.StatusForbidden, errNoCommands, ""},
		{"worker, no worker scope", WorkerAuthMiddleware(noWorkerScope, refused), bearerX, http.StatusForbidden, errNoWorkerScope, ""},
		{"any, no grant and producer unavailable", AnyAuthMiddleware(noGrant, down, cfg), bearerX, http.StatusServiceUnavailable, domain.ErrAuthUnavailable, "13"},
		{"any without validators", AnyAuthMiddleware(nil, nil, cfg), bearerX, http.StatusUnauthorized, errInvalidToken, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := runAuth(t, tc.handler, tc.header)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d", rec.Code, tc.wantStatus)
			}
			expectRefusal(t, rec, tc.want)
			if got := rec.Header().Get("Retry-After"); got != tc.wantRetry {
				t.Fatalf("Retry-After %q, want %q", got, tc.wantRetry)
			}
			for _, leak := range leakMarkers {
				if strings.Contains(strings.ToLower(rec.Body.String()), leak) {
					t.Fatalf("body leaks %q: %s", leak, rec.Body.String())
				}
			}
		})
	}
}

func TestWorkerShapeFailureKeepsFixedMessage(t *testing.T) {
	for _, tc := range []struct {
		claims *auth.Claims
		want   *domain.Error
	}{
		{&auth.Claims{Subject: "w", Scopes: []string{auth.ScopeClaim}, EventTypes: []string{}}, errNoCommands},
		{&auth.Claims{Subject: "w", Scopes: []string{auth.ScopeClaim}, EventTypes: []string{" "}}, errNoCommands},
		{&auth.Claims{Subject: "w"}, errNoWorkerScope},
		{&auth.Claims{Subject: "w", Scopes: []string{auth.ScopeAdmin}}, errNoWorkerScope},
		{&auth.Claims{Subject: "w", EventTypes: []string{"render"}}, errMissingScope},
	} {
		rec := runAuth(t, WorkerAuthMiddleware(fakeValidator{"x": tc.claims}, nil), bearerX)
		expectRefusal(t, rec, tc.want)
	}
	// The texts are the ones of the worker stream.
	for want, got := range map[authclaims.NotAWorker]*domain.Error{
		authclaims.NoCommands: errNoCommands, authclaims.NoScope: errMissingScope, authclaims.NoWorkerScope: errNoWorkerScope,
	} {
		if got.Code != domain.ErrForbidden.Code || got.Message != string(want) {
			t.Errorf("%+v, want forbidden with %q", got, want)
		}
	}
}

// A server that has no validator refuses every request as its own failure.
func TestServerWithoutAValidatorFailsAsInternal(t *testing.T) {
	expectRefusal(t, runAuth(t, AuthMiddleware(nil, &config.Config{}), bearerX), domain.ErrInternal)
	expectRefusal(t, runAuth(t, WorkerAuthMiddleware(nil, nil), bearerX), domain.ErrInternal)
}

func TestRequireWorkerScope(t *testing.T) {
	run := func(claims *auth.Claims) *httptest.ResponseRecorder {
		return runAuth(t, func(c *gin.Context) {
			if claims != nil {
				c.Set("workerClaims", claims)
			}
			RequireWorkerScope("codeq:nack")(c)
		}, "")
	}
	expectRefusal(t, run(nil), domain.ErrUnauthorized)
	rec := run(&auth.Claims{Scopes: []string{auth.ScopeClaim}})
	expectRefusal(t, rec, domain.ErrForbidden.Withf("the token lacks the scope codeq:nack"))
	if rec := run(&auth.Claims{Scopes: []string{"codeq:nack"}}); rec.Code != http.StatusOK {
		t.Fatalf("a token with the scope got %d %s", rec.Code, rec.Body.String())
	}
}

// emptyBuckets is a limiter that allows nothing. It notes the buckets it is
// asked for.
type emptyBuckets struct{ asked []string }

func (l *emptyBuckets) Allow(_ context.Context, scope, key string, _ ratelimit.Bucket) (ratelimit.Decision, error) {
	l.asked = append(l.asked, scope+" "+key)
	return ratelimit.Decision{RetryAfter: 2 * time.Second}, nil
}

// TestRateLimitAnswersWithTheCodeAndItsDetails also checks that a cancel counts
// against the bucket of the creates of the same producer.
func TestRateLimitAnswersWithTheCodeAndItsDetails(t *testing.T) {
	limiter := &emptyBuckets{}
	limits := ratelimit.NewAPI(limiter, ratelimit.Bucket{RequestsPerMinute: 1, BurstSize: 1}, ratelimit.Bucket{}, ratelimit.Bucket{})
	for _, op := range []ratelimit.Operation{ratelimit.CreateTask, ratelimit.CancelTask} {
		rec := runAuth(t, RateLimit(limits, op), bearerX)
		want := `{"error":"rate_limited","message":"the tenant sends more requests than it may (rateLimit.producer); try again in 2 seconds","operation":"` + op.Name + `","retryAfterSeconds":2,"scope":"producer"}`
		if rec.Code != http.StatusTooManyRequests || rec.Body.String() != want || rec.Header().Get("Retry-After") != "2" {
			t.Fatalf("got %d %s (Retry-After %q), want 429 %s", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"), want)
		}
	}
	if len(limiter.asked) != 2 || limiter.asked[0] != limiter.asked[1] {
		t.Fatalf("the buckets are %q, want the same one twice", limiter.asked)
	}
}
