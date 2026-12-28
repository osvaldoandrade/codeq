// Package apierror decides what a client is told about a failure. It is the
// one place that turns an error into the status and the body of an HTTP
// response, for the handlers, the middleware and the leader forwarder alike,
// and into the code and the text of a stream answer. docs/errors.md is the
// table for clients.
package apierror

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	keyError   = "error"
	keyMessage = "message"
	keyField   = "field"

	headerRetryAfter = "Retry-After"
	headerChallenge  = "WWW-Authenticate"

	// statusClientGone marks, in logs and metrics, a request whose client
	// left before the answer. No client ever reads it.
	statusClientGone = 499

	// answeredKey holds, on a request that Write answered, the code.
	answeredKey = "codeq.apierror.code"
)

// statuses is the HTTP status of every code.
var statuses = map[string]int{
	domain.ErrInvalidRequest.Code: http.StatusBadRequest,

	domain.ErrUnauthorized.Code: http.StatusUnauthorized,

	domain.ErrForbidden.Code:           http.StatusForbidden,
	domain.ErrBindingScopeDenied.Code:  http.StatusForbidden,
	domain.ErrRouteNotAllowed.Code:     http.StatusForbidden,
	domain.ErrEventTypeNotAllowed.Code: http.StatusForbidden,
	domain.ErrWebhookNotAllowed.Code:   http.StatusForbidden,
	domain.ErrNotLeaseOwner.Code:       http.StatusForbidden,
	domain.ErrBatchRefused.Code:        http.StatusForbidden,

	domain.ErrNotFound.Code:     http.StatusNotFound,
	domain.ErrTaskNotFound.Code: http.StatusNotFound,

	domain.ErrTaskInProgress.Code:      http.StatusConflict,
	domain.ErrTaskNotInProgress.Code:   http.StatusConflict,
	domain.ErrTaskAlreadyFinished.Code: http.StatusConflict,
	domain.ErrCancelNotRequested.Code:  http.StatusConflict,
	domain.ErrTaskNotInDLQ.Code:        http.StatusConflict,
	domain.ErrIdempotencyConflict.Code: http.StatusConflict,
	domain.ErrTaskIDConflict.Code:      http.StatusConflict,
	domain.ErrTopicInUse.Code:          http.StatusConflict,
	domain.ErrMemberRefused.Code:       http.StatusConflict,
	domain.ErrQuorumAtRisk.Code:        http.StatusConflict,
	domain.ErrBackupInProgress.Code:    http.StatusConflict,
	domain.ErrLeadershipSplit.Code:     http.StatusConflict,

	domain.ErrTaskExpired.Code: http.StatusGone,

	domain.ErrPayloadTooLarge.Code: http.StatusRequestEntityTooLarge,

	domain.ErrValidationFailed.Code: http.StatusUnprocessableEntity,

	domain.ErrRateLimited.Code:            http.StatusTooManyRequests,
	domain.ErrQueueFull.Code:              http.StatusTooManyRequests,
	domain.ErrQuotaExceeded.Code:          http.StatusTooManyRequests,
	domain.ErrStorageCapacity.Code:        http.StatusTooManyRequests,
	domain.ErrAbsoluteExpiryCapacity.Code: http.StatusTooManyRequests,

	domain.ErrInternal.Code: http.StatusInternalServerError,

	domain.ErrLeaderForwardInterrupted.Code: http.StatusBadGateway,

	domain.ErrLeaderUnavailable.Code:  http.StatusServiceUnavailable,
	domain.ErrAuthUnavailable.Code:    http.StatusServiceUnavailable,
	domain.ErrFeatureUnavailable.Code: http.StatusServiceUnavailable,
	domain.ErrNotReady.Code:           http.StatusServiceUnavailable,
	domain.ErrMemberNotReady.Code:     http.StatusServiceUnavailable,

	domain.ErrLeaderForwardTimeout.Code: http.StatusGatewayTimeout,
	domain.ErrOutcomeUnknown.Code:       http.StatusGatewayTimeout,
}

// retryAfter is the Retry-After, in seconds, of the codes whose cause passes
// by itself. The codes with a delay of their own (rate_limited,
// auth_unavailable) come with the header already set. A code that leaves the
// outcome unknown never gets one: it would invite a blind retry.
var retryAfter = map[string]string{
	domain.ErrLeaderUnavailable.Code: "1",
	domain.ErrMemberNotReady.Code:    "5",
	// Each task a worker claims makes room for another.
	domain.ErrQueueFull.Code: "5",
	// Space returns as workers drain the queue and cleanup and compaction
	// reclaim it: a hint, not a promise.
	domain.ErrStorageCapacity.Code:        "30",
	domain.ErrAbsoluteExpiryCapacity.Code: "30",
}

// Status returns the HTTP status of a code, and 500 for an unknown one.
func Status(code string) int {
	if status, known := statuses[code]; known {
		return status
	}
	return http.StatusInternalServerError
}

// DecidedFromTheStore reports whether the outcome of a write says something
// that the store of this node has to bear out: err is nil, or a refusal with a
// status that StatusDecidedFromTheStore names. A node that leads a Raft group
// gives such an answer only once its leadership is confirmed (ADR 0028).
func DecidedFromTheStore(err error) bool {
	return err == nil || StatusDecidedFromTheStore(Status(domain.CodeOf(err)))
}

// Confirmed returns err, the outcome of a write, unless that outcome was
// decided from the store of a node whose leadership is not confirmed: then it
// returns the error of a node that does not lead, and nothing was written for
// it. The request of ctx says which groups to ask (leadership.Request); a
// context without one needs nothing, as on a node without Raft.
func Confirmed(ctx context.Context, err error) error {
	if !DecidedFromTheStore(err) {
		return err
	}
	if lost := leadership.Confirm(ctx); lost != nil {
		return lost
	}
	return err
}

// StatusDecidedFromTheStore reports whether an answer with an HTTP status may
// depend on what is stored. An answer of 500 and above says that the request
// failed, and nothing about the store. A 429 tells the caller to come back
// later, which it does whatever this node knows. Everything else may.
func StatusDecidedFromTheStore(status int) bool {
	return status < http.StatusInternalServerError && status != http.StatusTooManyRequests
}

// Write answers the request with err and aborts it. The body is
//
//	{"error": "<code>", "message": "<text>"}
//
// with the fields of extra, and with "field" when err names the request field
// it refuses. A failure of the server answers "internal" and keeps its cause
// for the log.
func Write(c *gin.Context, err error, extra ...gin.H) {
	if errors.Is(err, context.Canceled) && c.Request.Context().Err() != nil {
		c.Set(answeredKey, "")
		c.AbortWithStatus(statusClientGone)
		return
	}
	e := Item(c, err)
	c.Set(answeredKey, e.Code)
	body := gin.H{keyError: e.Code, keyMessage: e.Message}
	var refused interface{ InvalidField() string }
	if errors.As(err, &refused) {
		body[keyField] = refused.InvalidField()
	}
	for _, fields := range extra {
		for key, value := range fields {
			body[key] = value
		}
	}
	if delay := retryAfter[e.Code]; delay != "" && c.Writer.Header().Get(headerRetryAfter) == "" {
		c.Header(headerRetryAfter, delay)
	}
	status := Status(e.Code)
	if status == http.StatusUnauthorized {
		c.Header(headerChallenge, challenge(c.Request))
	}
	c.AbortWithStatusJSON(status, body)
}

// challenge tells the client of a 401 to come with a bearer token (RFC 6750), or
// that the one it has sent is not good.
func challenge(r *http.Request) string {
	if r.Header.Get("Authorization") == "" {
		return `Bearer realm="codeq"`
	}
	return `Bearer realm="codeq", error="invalid_token"`
}

// Answered returns the code that Write answered the request with, and false
// when Write did not answer it. The code is empty when the client had left, so
// that nobody read an answer.
func Answered(c *gin.Context) (string, bool) {
	v, failed := c.Get(answeredKey)
	code, _ := v.(string)
	return code, failed
}

// Item returns the code and the message for one failed item of a batch whose
// other items may have succeeded. Like Write it keeps the cause of a failure
// of the server for the log.
func Item(c *gin.Context, err error) *domain.Error {
	e := describe(err)
	logFailure(c.Request.Context(), slog.Default(), e, err, "route", c.FullPath(), "method", c.Request.Method, "requestId", c.GetString("request_id"))
	return e
}

// Stream returns the code and the message for a request of a gRPC stream that
// failed. Like Write it keeps the cause of a failure of the server for the
// log, where attrs say which stream it was; nil means the default logger. The
// failure of a stream that has ended is not logged: nobody waits for its
// answer.
func Stream(ctx context.Context, logger *slog.Logger, err error, attrs ...any) *domain.Error {
	if logger == nil {
		logger = slog.Default()
	}
	e := describe(err)
	if !errors.Is(err, context.Canceled) || ctx.Err() == nil {
		logFailure(ctx, logger, e, err, attrs...)
	}
	return e
}

// describe returns what the client is told about err. A code without a status
// was never declared, so it does not leave the server.
func describe(err error) *domain.Error {
	e := domain.AsError(err)
	if e == nil {
		return domain.ErrInternal
	}
	if _, known := statuses[e.Code]; !known {
		return domain.ErrInternal
	}
	return e
}

// logFailure writes the cause of a failure the client cannot see: one that is
// the server's, and a write with an unknown outcome.
func logFailure(ctx context.Context, logger *slog.Logger, e *domain.Error, err error, attrs ...any) {
	level := slog.LevelError
	switch e.Code {
	case domain.ErrInternal.Code:
	case domain.ErrOutcomeUnknown.Code:
		level = slog.LevelWarn
	default:
		return
	}
	logger.Log(ctx, level, "request failed", append([]any{"event", "codeq_request_failed", "code", e.Code, "error", err}, attrs...)...)
}

// Body returns the error of a request body that could not be read as the
// route expects it: payload_too_large when a limit cut it, invalid_request
// with the reason otherwise.
func Body(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return limits.BodyTooLarge(tooLarge.Limit)
	}
	return domain.ErrInvalidRequest.Withf("invalid body: %s", firstReason(err))
}

// firstReason is the first line of a decoding error. The validator writes one
// line per field and starts it with the name of a Go type, which it cuts off.
func firstReason(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	if _, reason, found := strings.Cut(line, "Error:"); found {
		return reason
	}
	return line
}
