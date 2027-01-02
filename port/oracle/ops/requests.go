//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var requestOps = []Op{
	{
		Name: "http.request", In: "method path claims body", Out: "status body calls",
		From: "internal/bootstrap/server.SetupMappings with the middleware and the services of the server, in front of a storage that answers the same each time and finds a task of the worker w1 under every ID; both validators accept the token and return the claims; a batch has 3 items at most; calls are what the handlers ask of the services for tasks and results, and what the other services ask of the storage",
		Do: func(in Args) Answer {
			claims, storage := says{in.claims(2), nil, new(string)}, &asked{calls: []call{}}
			request := newRequest(in.Text(0), in.Text(1), http.Header{"Authorization": {"Bearer t"}}, in.Bytes(3))
			return ask(newApplication(validators{claims, claims}, storage), storage, request).brief()
		},
	},
	{
		Name: "http.access", In: "method path headers producer worker role_header retry_after_ns", Out: "status body headers token calls",
		From: "the same as http.request, for a request without a body and with these headers, and one whose Content-Length is the one among them; token is what a validator gets to look at; each validator is the claims that it returns, or refused, or unavailable and how long in nanoseconds, or none; role_header is devAllowRoleHeader, and with retry_after_ns no tenant may send more for that long",
		Do: func(in Args) Answer {
			headers := http.Header{}
			for name, value := range decoded[map[string]string](in, 2) {
				headers.Set(name, value)
			}
			storage := &asked{calls: []call{}}
			token := ""
			app := newApplication(validators{in.validator(3, &token), in.validator(4, &token)}, storage)
			if app.Config.DevAllowRoleHeader = in.Bool(5); in.Int64(6) > 0 {
				some := ratelimit.Bucket{RequestsPerMinute: 1, BurstSize: 1}
				app.RateLimits = ratelimit.NewAPI(refuses{time.Duration(in.Int64(6))}, some, some, some)
			}
			return ask(app, storage, newRequest(in.Text(0), in.Text(1), headers, nil)).whole(&token)
		},
	},
	{
		Name: "error.table", In: "", Out: "table", From: "pkg/domain.ErrorCodes and the messages declared with them, internal/server/apierror.Status, internal/server/apierror.StatusDecidedFromTheStore, pkg/domain.RetryAfter",
		Do: func(Args) Answer { return ok(encoded(errorTable())) },
	},
	{
		Name: "error.answer", In: "code message retry_after_ns token", Out: "status body retry_after challenge", From: "internal/server/apierror.Write, for a request with that header Authorization",
		Do: func(in Args) Answer {
			err := &domain.Error{Code: in.Text(0), Message: in.Text(1), RetryAfter: time.Duration(in.Int64(2))}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			c.Request.Header.Set("Authorization", in.Text(3))
			apierror.Write(c, err)
			return ok(recorder.Code, recorder.Body.Bytes(), recorder.Header().Get("Retry-After"), recorder.Header().Get("WWW-Authenticate"))
		},
	},
}

// errorRow is what a client can rely on for an error code.
type errorRow struct {
	Code             string `json:"code"`
	Status           int    `json:"status"`
	Message          string `json:"message"`
	RetryAfter       int64  `json:"retryAfterSeconds,omitempty"`
	DecidedFromStore bool   `json:"decidedFromTheStore"`
}

func errorTable() []errorRow {
	rows := make([]errorRow, 0, len(perCode))
	for _, declared := range perCode {
		status := apierror.Status(declared.Code)
		wait, _ := domain.RetryAfter(declared)
		rows = append(rows, errorRow{declared.Code, status, declared.Message, int64(wait.Seconds()), apierror.StatusDecidedFromTheStore(status)})
	}
	return rows
}

// requestID is the one of every request that has none. The server would make up a new one.
const requestID = "r1"

func newRequest(method, path string, headers http.Header, body []byte) *http.Request {
	request, err := http.NewRequest(method, path, bytes.NewReader(body)) //nolint:noctx // nobody cancels it.
	if err != nil {
		panic(badQuestion(err.Error()))
	}
	request.Header = headers
	if length, err := strconv.ParseInt(headers.Get("Content-Length"), 10, 64); err == nil {
		request.ContentLength = length
	}
	if headers.Get(idHeader) == "" {
		headers.Set(idHeader, requestID)
	}
	return request
}

const idHeader = "X-Request-Id"

// response is what the server answered, and what it asked for.
type response struct {
	*httptest.ResponseRecorder
	storage *asked
	// madeUp is the ID that the server gave a request whose own it does not take.
	madeUp string
}

func ask(app *server.Application, storage *asked, request *http.Request) response {
	return answered(newServer(app), storage, request)
}

func answered(api http.Handler, storage *asked, request *http.Request) response {
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, request)
	r := response{recorder, storage, ""}
	if id := recorder.Header().Get(idHeader); id != request.Header.Get(idHeader) {
		r.madeUp = id
	}
	return r
}

func (r response) text() string {
	if r.storage.now == "" {
		return r.Body.String()
	}
	return strings.ReplaceAll(r.Body.String(), r.storage.now, "now")
}

func (r response) brief() Answer { return ok(r.Code, r.text(), encoded(r.storage.calls)) }

func (r response) whole(token *string) Answer {
	headers := make(map[string]string, len(r.Header()))
	for name := range r.Header() {
		headers[name] = strings.Join(r.Header()[name], ", ")
	}
	hide := func(text []byte) []byte {
		if r.madeUp == "" {
			return text
		}
		return bytes.ReplaceAll(text, []byte(r.madeUp), []byte("new"))
	}
	return ok(r.Code, r.text(), hide(encoded(headers)), *token, hide(encoded(r.storage.calls)))
}

// refuses is a rate limiter that lets nobody through.
type refuses struct{ wait time.Duration }

// Allow refuses, and says how long to wait.
func (l refuses) Allow(context.Context, string, string, ratelimit.Bucket) (ratelimit.Decision, error) {
	return ratelimit.Decision{RetryAfter: l.wait}, nil
}

// says is a validator that says the same of every token.
type says struct {
	claims *auth.Claims
	reason error
	// asked is the token that it has looked at last.
	asked *string
}

// Validate looks at no token.
func (v says) Validate(token string) (*auth.Claims, error) {
	*v.asked = token
	return v.claims, v.reason
}

// validator returns a field that says what a validator does.
func (a Args) validator(i int, asked *string) auth.Validator {
	said, wait, _ := strings.Cut(a.Text(i), " ")
	switch said {
	case "none":
		return nil
	case "refused":
		return says{nil, errors.New("the token has another issuer"), asked}
	case "unavailable":
		after, err := strconv.ParseInt(wait, 10, 64)
		if err != nil {
			panic(badQuestion(err.Error()))
		}
		return says{nil, &auth.UnavailableError{RetryAfter: time.Duration(after)}, asked}
	default:
		return says{a.claims(i), nil, asked}
	}
}

// Quiet keeps the code of the server from writing into the standard output, where the
// answers go, and from logging what it refuses. It also makes UTC the zone of the
// process, so that the answers are the same on every machine, and has the trace contexts
// read as the server does when it starts.
func Quiet() {
	time.Local = time.UTC
	gin.SetMode(gin.ReleaseMode)
	slog.SetDefault(slog.New(slog.DiscardHandler))
	if _, err := tracing.Setup(context.Background(), tracing.Config{}, slog.Default()); err != nil {
		panic(err)
	}
}
