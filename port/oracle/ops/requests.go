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
		From: "internal/bootstrap/server.SetupMappings with the middleware, the services and the store of the server; the store holds what the requests named filling in port/oracle/ops/storage.go put there, and it is another one for every question; the time is 2026-10-19T12:31:00.123456789Z, and the IDs that the server makes up are 00000000-0000-0000-0000-000000000001 and so on, in the order in which the answer has them; both validators accept the token and return the claims; a batch has 3 items at most; calls are what the handlers ask of the services for tasks and results, what the other services ask of the store, and the records that the trail has afterwards",
		Do: func(in Args) Answer {
			claims := says{in.claims(2), nil, new(string)}
			request := newRequest(in.Text(0), in.Text(1), http.Header{"Authorization": {"Bearer t"}}, in.Bytes(3))
			return ask(in, validators{claims, claims}, request).brief()
		},
	},
	{
		Name: "http.access", In: "method path headers producer worker role_header retry_after_ns", Out: "status body headers token calls",
		From: "the same as http.request, for a request without a body and with these headers, and one whose Content-Length is the one among them; token is what a validator gets to look at; each validator is the claims that it returns, or refused, or unavailable and how long in nanoseconds, or for a worker none, because a server always has one for producers; role_header is devAllowRoleHeader, and with retry_after_ns no tenant may send more for that long",
		Do: func(in Args) Answer {
			headers := http.Header{}
			for name, value := range decoded[map[string]string](in, 2) {
				headers.Set(name, value)
			}
			token := ""
			tokens := validators{in.validator(3, &token), in.validator(4, &token)}
			if tokens.producer == nil {
				panic(badQuestion("every server has a validator for producers"))
			}
			return ask(in, tokens, newRequest(in.Text(0), in.Text(1), headers, nil), func(app *server.Application) {
				if app.Config.DevAllowRoleHeader = in.Bool(5); in.Int64(6) > 0 {
					app.RateLimits = refusing(time.Duration(in.Int64(6)))
				}
			}).whole(&token)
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
	calls *asked
	ids   *ids
	// madeUp is the ID that the server gave a request whose own it does not take.
	madeUp string
}

// ask sends the request of a question to a server with a store of its own.
func ask(question Args, tokens validators, request *http.Request, change ...func(*server.Application)) response {
	cfg := newConfig()
	s := newStorage(cfg)
	defer s.close()
	app := newApplication(cfg, tokens, s)
	for _, apply := range change {
		apply(app)
	}
	r := answered(newServer(app), s.asked, question, request)
	s.left()
	return r
}

func answered(api http.Handler, calls *asked, question Args, request *http.Request) response {
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, request)
	r := response{recorder, calls, newIDs(question), ""}
	if id := recorder.Header().Get(idHeader); id != request.Header.Get(idHeader) {
		r.madeUp = id
	}
	return r
}

// plain has nothing of this run in the text: theNow is in the place of the time of the machine,
// and the IDs are those of every run.
func (r response) plain(text []byte) []byte {
	if r.calls.machineTime != "" {
		text = bytes.ReplaceAll(text, []byte(r.calls.machineTime), []byte(theNow.Format(time.RFC3339)))
	}
	return r.ids.plain(text)
}

func (r response) brief() Answer {
	return ok(r.Code, r.plain(r.Body.Bytes()), r.plain(encoded(r.calls.calls)))
}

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
	return ok(r.Code, r.plain(r.Body.Bytes()), hide(encoded(headers)), *token, hide(r.plain(encoded(r.calls.calls))))
}

// refusing are limits that let nobody through.
func refusing(wait time.Duration) *ratelimit.API {
	some := ratelimit.Bucket{RequestsPerMinute: 1, BurstSize: 1}
	return ratelimit.NewAPI(refuses{wait}, some, some, some)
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
