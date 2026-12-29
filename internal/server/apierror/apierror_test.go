package apierror

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// serve answers one request with handle and returns the answer and the log.
func serve(t *testing.T, handle gin.HandlerFunc) (*httptest.ResponseRecorder, string) {
	t.Helper()
	return serveContext(t.Context(), t, handle)
}

func serveContext(ctx context.Context, t *testing.T, handle gin.HandlerFunc) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var log strings.Builder
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(before)

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST("/tasks/:id", func(c *gin.Context) { c.Set("request_id", "req-7") }, handle)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/tasks/t-1", http.NoBody))
	return rec, log.String()
}

func TestEveryCodeHasAStatus(t *testing.T) {
	declared := map[string]bool{}
	for _, code := range domain.ErrorCodes() {
		declared[code] = true
		if status, ok := statuses[code]; !ok || status < 400 || status > 599 {
			t.Errorf("code %q has the status %d", code, status)
		}
	}
	for code := range statuses {
		if !declared[code] {
			t.Errorf("code %q has a status and is not declared in pkg/domain", code)
		}
	}
	if got := Status("no_such_code"); got != http.StatusInternalServerError {
		t.Errorf("unknown code: status %d, want 500", got)
	}
}

func TestWriteAnswersWithCodeAndMessage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		extra      []gin.H
		status     int
		body       string
		retryAfter string
	}{
		{
			name: "the value of a code", err: domain.ErrTaskNotInDLQ, status: http.StatusConflict,
			body: `{"error":"task_not_in_dlq","message":"this task is not in the dead-letter queue"}`,
		},
		{
			name: "wrapped", err: fmt.Errorf("read t-1: %w", domain.ErrTaskNotFound), status: http.StatusNotFound,
			body: `{"error":"task_not_found","message":"no such task"}`,
		},
		{
			name: "a message of its own and extra fields", err: domain.ErrInvalidRequest.Withf("count must be at most 10"),
			extra: []gin.H{{"index": 3}, {"scope": "worker"}}, status: http.StatusBadRequest,
			body: `{"error":"invalid_request","index":3,"message":"count must be at most 10","scope":"worker"}`,
		},
		{
			name: "a leader is on its way", err: domain.ErrLeaderUnavailable, status: http.StatusServiceUnavailable,
			body: `{"error":"leader_unavailable","message":"` + domain.ErrLeaderUnavailable.Message + `"}`, retryAfter: "1",
		},
		{
			name: "the volume is full", err: domain.ErrStorageCapacity, status: http.StatusTooManyRequests,
			body: `{"error":"storage_capacity","message":"` + domain.ErrStorageCapacity.Message + `"}`, retryAfter: "30",
		},
		{
			name: "a full queue", err: domain.ErrQueueFull.Withf("full"), status: http.StatusTooManyRequests,
			body: `{"error":"queue_full","message":"full"}`, retryAfter: "5",
		},
		{
			name: "a quota that no waiting frees", err: domain.ErrQuotaExceeded, status: http.StatusTooManyRequests,
			body: `{"error":"quota_exceeded","message":"` + domain.ErrQuotaExceeded.Message + `"}`,
		},
		{
			name: "a topic field", err: &queuetopic.ValidationError{Field: "maxAttempts", Message: "must be positive"}, status: http.StatusUnprocessableEntity,
			body: `{"error":"validation_failed","field":"maxAttempts","message":"invalid maxAttempts: must be positive"}`,
		},
		{
			name: "a missing topic", err: &queuetopic.NotFoundError{TopicID: "acme.a"}, status: http.StatusNotFound,
			body: `{"error":"not_found","message":"queue topic \"acme.a\" not found"}`,
		},
		{
			name: "a topic in use", err: &queuetopic.ConflictError{TopicID: "acme.a"}, status: http.StatusConflict,
			body: `{"error":"topic_in_use","message":"queue topic \"acme.a\" still holds tasks with an absolute deadline, or their replay records"}`,
		},
		{
			name: "a topic catalog that is off", err: &queuetopic.UnavailableError{Reason: "off"}, status: http.StatusServiceUnavailable,
			body: `{"error":"feature_unavailable","message":"queue topic administration unavailable: off"}`,
		},
		{
			name: "a schedule field", err: fmt.Errorf("upsert: %w", &schedule.ValidationError{Field: "cron", Message: "is required"}), status: http.StatusUnprocessableEntity,
			body: `{"error":"validation_failed","field":"cron","message":"invalid cron: is required"}`,
		},
		{
			name: "a missing schedule", err: &schedule.NotFoundError{ScheduleID: "acme.a"}, status: http.StatusNotFound,
			body: `{"error":"not_found","message":"schedule \"acme.a\" not found"}`,
		},
		{
			name: "schedules that are off", err: &schedule.UnavailableError{Reason: "off"}, status: http.StatusServiceUnavailable,
			body: `{"error":"feature_unavailable","message":"schedules unavailable: off"}`,
		},
		{
			name: "a webhook the policy refuses", err: &webhookpolicy.DeniedError{Reason: webhookpolicy.ReasonHost, Detail: "host x"}, status: http.StatusBadRequest,
			body: `{"error":"invalid_request","message":"destination not allowed: host x"}`,
		},
	} {
		rec, log := serve(t, func(c *gin.Context) { Write(c, tc.err, tc.extra...) })
		if rec.Code != tc.status || rec.Body.String() != tc.body {
			t.Errorf("%s: %d %s; want %d %s", tc.name, rec.Code, rec.Body.String(), tc.status, tc.body)
		}
		if got := rec.Header().Get("Retry-After"); got != tc.retryAfter {
			t.Errorf("%s: Retry-After %q, want %q", tc.name, got, tc.retryAfter)
		}
		if log != "" {
			t.Errorf("%s: a refusal was logged as a failure: %s", tc.name, log)
		}
	}
}

func TestWriteKeepsAHandlersRetryAfter(t *testing.T) {
	rec, _ := serve(t, func(c *gin.Context) {
		c.Header("Retry-After", "7")
		Write(c, domain.ErrLeaderUnavailable)
	})
	if got := rec.Header().Get("Retry-After"); got != "7" {
		t.Fatalf("Retry-After %q, want the 7 the handler set", got)
	}
}

// TestWriteChallengesOnlyA401: the client learns which kind of token to send, and
// that the one it has sent is not good.
func TestWriteChallengesOnlyA401(t *testing.T) {
	for _, tc := range []struct {
		err         *domain.Error
		token, want string
	}{
		{domain.ErrUnauthorized, "", `Bearer realm="codeq"`},
		{domain.ErrUnauthorized, "Bearer x", `Bearer realm="codeq", error="invalid_token"`},
		{domain.ErrForbidden, "Bearer x", ""},
	} {
		rec, _ := serve(t, func(c *gin.Context) {
			c.Request.Header.Set("Authorization", tc.token)
			Write(c, tc.err)
		})
		if got := rec.Header().Get("WWW-Authenticate"); got != tc.want {
			t.Errorf("%s for the token %q: WWW-Authenticate %q, want %q", tc.err.Code, tc.token, got, tc.want)
		}
	}
}

// TestWriteKeepsCausesForTheLog: the client learns that the server failed and
// the operator learns why.
func TestWriteKeepsCausesForTheLog(t *testing.T) {
	cause := errors.New("open /var/lib/codeq/000042.sst: input/output error")
	for _, tc := range []struct {
		name  string
		err   error
		want  *domain.Error
		level string
	}{
		{"a storage failure", cause, domain.ErrInternal, "ERROR"},
		{"a code nobody declared", &domain.Error{Code: "made_up", Message: cause.Error()}, domain.ErrInternal, "ERROR"},
		{"an unknown outcome", fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, cause), domain.ErrOutcomeUnknown, "WARN"},
		{"half a message", fmt.Errorf("%w (%w)", domain.ErrPublishIncomplete, cause), domain.ErrPublishIncomplete, "WARN"},
	} {
		rec, log := serve(t, func(c *gin.Context) { Write(c, tc.err) })
		body, _ := json.Marshal(tc.want)
		if rec.Code != Status(tc.want.Code) || rec.Body.String() != string(body) || rec.Header().Get("Retry-After") != "" {
			t.Errorf("%s: %d %s; want %d %s", tc.name, rec.Code, rec.Body.String(), Status(tc.want.Code), body)
		}
		for _, part := range []string{cause.Error(), `"level":"` + tc.level + `"`, `"code":"` + tc.want.Code + `"`, `"route":"/tasks/:id"`, `"requestId":"req-7"`} {
			if !strings.Contains(log, part) {
				t.Errorf("%s: the log misses %s: %s", tc.name, part, log)
			}
		}
	}
}

// TestWriteForAClientThatLeft: the failure is the client's own and nobody
// reads the answer, so it is no error of the server.
func TestWriteForAClientThatLeft(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec, log := serveContext(ctx, t, func(c *gin.Context) { Write(c, fmt.Errorf("claim: %w", c.Request.Context().Err())) })
	if rec.Code != statusClientGone || rec.Body.Len() != 0 || log != "" {
		t.Fatalf("%d %q, log %q; want 499, no body and no log", rec.Code, rec.Body.String(), log)
	}
	// The same error while the client waits is a failure like any other.
	rec, log = serve(t, func(c *gin.Context) { Write(c, context.Canceled) })
	if rec.Code != http.StatusInternalServerError || log == "" {
		t.Fatalf("a cancellation inside the server: %d, log %q", rec.Code, log)
	}
}

// TestAnsweredGivesTheCode: what runs around a handler learns how the request
// failed without reading the answer back.
func TestAnsweredGivesTheCode(t *testing.T) {
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		handle gin.HandlerFunc
		code   string
		failed bool
	}{
		{"a success", t.Context(), func(c *gin.Context) { c.Status(http.StatusNoContent) }, "", false},
		{"a refusal", t.Context(), func(c *gin.Context) { Write(c, fmt.Errorf("delete: %w", domain.ErrTaskInProgress)) }, "task_in_progress", true},
		{"a failure of the server", t.Context(), func(c *gin.Context) { Write(c, errors.New("disk on fire")) }, "internal", true},
		{"an item of a batch that went on", t.Context(), func(c *gin.Context) { _ = Item(c, domain.ErrTaskNotFound) }, "", false},
		{"a client that left", gone, func(c *gin.Context) { Write(c, context.Canceled) }, "", true},
	} {
		var code string
		var failed bool
		serveContext(tc.ctx, t, func(c *gin.Context) {
			tc.handle(c)
			code, failed = Answered(c)
		})
		if code != tc.code || failed != tc.failed {
			t.Errorf("%s: Answered = %q, %v; want %q, %v", tc.name, code, failed, tc.code, tc.failed)
		}
	}
}

func TestWriteStopsTheRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/", func(c *gin.Context) { Write(c, domain.ErrForbidden) }, func(c *gin.Context) { c.String(http.StatusOK, "reached") })
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "reached") {
		t.Fatalf("%d %s: the next handler ran", rec.Code, rec.Body.String())
	}
}

func TestItemDescribesOneRefusalOfABatch(t *testing.T) {
	for err, want := range map[error]*domain.Error{
		fmt.Errorf("item: %w", domain.ErrNotLeaseOwner): domain.ErrNotLeaseOwner,
		errors.New("disk on fire"):                      domain.ErrInternal,
		nil:                                             domain.ErrInternal,
	} {
		var got *domain.Error
		_, log := serve(t, func(c *gin.Context) { got = Item(c, err) })
		if got != want || (log == "") != (want != domain.ErrInternal) {
			t.Errorf("Item(%v) = %v, log %q; want %v", err, got, log, want)
		}
	}
}

// TestStreamDescribesAFailureAndLogsItsCause: a stream has no response to
// write, so it gets the code and the message, and the cause goes to the log
// with what the caller says about the stream.
func TestStreamDescribesAFailureAndLogsItsCause(t *testing.T) {
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	disk := errors.New("disk on fire")
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		err    error
		want   *domain.Error
		logged bool
	}{
		{"a refusal", t.Context(), fmt.Errorf("nack: %w", domain.ErrTaskNotInProgress), domain.ErrTaskNotInProgress, false},
		{"a failure of the server", t.Context(), disk, domain.ErrInternal, true},
		{"an unknown outcome", t.Context(), fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, disk), domain.ErrOutcomeUnknown, true},
		{"half a message", t.Context(), fmt.Errorf("%w (%w)", domain.ErrPublishIncomplete, disk), domain.ErrPublishIncomplete, true},
		{"a failure after the stream ended", gone, disk, domain.ErrInternal, true},
		{"the end of the stream itself", gone, gone.Err(), domain.ErrInternal, false},
	} {
		var log strings.Builder
		got := Stream(tc.ctx, slog.New(slog.NewTextHandler(&log, nil)), tc.err, "route", "grpc_worker_stream", "tenantId", "acme")
		if got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if logged := strings.Contains(log.String(), "disk on fire") && strings.Contains(log.String(), "route=grpc_worker_stream tenantId=acme"); logged != tc.logged {
			t.Errorf("%s: log %q, want the cause logged = %v", tc.name, log.String(), tc.logged)
		}
	}
	if got := Stream(t.Context(), nil, domain.ErrRateLimited); got != domain.ErrRateLimited {
		t.Errorf("without a logger: %v", got)
	}
}

func TestBodySaysWhyABodyWasRefused(t *testing.T) {
	type request struct {
		Command string `json:"command" binding:"required"`
		Count   int    `json:"count"`
	}
	read := func(body string, limit int64) error {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		if limit > 0 {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		}
		var req request
		return c.ShouldBindJSON(&req)
	}
	for _, tc := range []struct {
		name string
		err  error
		want *domain.Error
		says string
	}{
		{"cut by a limit", read(`{"command":"`+strings.Repeat("x", 100)+`"}`, 50), domain.ErrPayloadTooLarge, "50 bytes"},
		{"no JSON", read(`{"command"`, 0), domain.ErrInvalidRequest, "invalid body: "},
		{"a field of another type", read(`{"command":"c","count":"x"}`, 0), domain.ErrInvalidRequest, "count"},
		{"a missing field", read(`{}`, 0), domain.ErrInvalidRequest, "invalid body: Field validation for 'Command' failed"},
		{"empty", io.EOF, domain.ErrInvalidRequest, "invalid body: EOF"},
	} {
		got := domain.AsError(Body(tc.err))
		if tc.err == nil || got.Code != tc.want.Code || !strings.Contains(got.Message, tc.says) {
			t.Errorf("%s: %v (from %v); want %s saying %q", tc.name, got, tc.err, tc.want.Code, tc.says)
		}
	}
}

// lostGroup is the Raft group of a node that leads it no more and has not noticed.
type lostGroup struct{ asked int }

func (*lostGroup) LeadershipMark() leadership.Mark { return leadership.Mark{Term: 1, Leads: true} }

func (g *lostGroup) ConfirmLeadership(context.Context, leadership.Mark) error {
	g.asked++
	return domain.ErrLeaderUnavailable
}

// What a former leader has read may be old, so its answer is that it does not lead. An
// outcome that says nothing about the store is the answer as it is, and costs no round.
func TestAnOutcomeFromTheStoreNeedsTheLeader(t *testing.T) {
	broken := errors.New("the disk is broken")
	for name, tc := range map[string]struct {
		outcome   error
		fromStore bool
	}{
		"the write is done":            {nil, true},
		"there is no such task":        {domain.ErrTaskNotFound, true},
		"another worker has the lease": {domain.ErrNotLeaseOwner, true},
		"the ID is taken":              {domain.ErrTaskIDConflict, true},
		"no node leads":                {domain.ErrLeaderUnavailable, false},
		"the outcome is not known":     {domain.ErrOutcomeUnknown, false},
		"the server has failed":        {broken, false},
		"the tenant is over its rate":  {domain.ErrRateLimited, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := DecidedFromTheStore(tc.outcome); got != tc.fromStore {
				t.Errorf("decided from the store: %v, want %v", got, tc.fromStore)
			}
			group := &lostGroup{}
			ctx, _ := leadership.Begin(t.Context(), []leadership.Group{group})
			want, rounds := tc.outcome, 0
			if tc.fromStore {
				want, rounds = domain.ErrLeaderUnavailable, 1
			}
			if got := Confirmed(ctx, tc.outcome); !errors.Is(got, want) || group.asked != rounds {
				t.Errorf("on a former leader: %v after %d rounds, want %v after %d", got, group.asked, want, rounds)
			}
			if got := Confirmed(t.Context(), tc.outcome); !errors.Is(got, tc.outcome) {
				t.Errorf("on a node without Raft: %v, want %v", got, tc.outcome)
			}
		})
	}
}
