package tasks

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	codeIdempotencyConflict = "idempotency_conflict"
	errorField              = "error"
	errCommandRequired      = "command is required"
	errInvalidIdempotency   = "invalid 'idempotencyKey'"
	maxLoggedRequestID      = 128
	unmatchedRoute          = "unmatched"
	conflictKindBinding     = "binding"
	conflictKindToken       = "token"
)

// validIdempotencyKey rejects a client key containing NUL for every token
// kind, so no caller can write a component of a stored key.
func validIdempotencyKey(key string) bool {
	return coretask.ValidIdempotencyKey(key)
}

// storageIdempotencyKey returns the key the repository indexes for a client
// key. Every form is scoped by the tenant of the verified token (ADR 0018
// rule 3), so two tenants can use the same client key:
//
//	binding token   tid + "\x00" + eventType + "\x00" + key
//	any other token tid + "\x00" + key
//
// tid and eventType come from the token (both restricted to [a-z0-9-], so
// they never contain NUL) and the client key may not contain NUL either.
// internal/core/task holds the forms and the proof that no two of them, and
// no two inputs of one form, share a stored key. An empty key stays empty.
func storageIdempotencyKey(scope *authclaims.BindingScope, tenantID, key string) string {
	if scope != nil {
		return coretask.BindingIdempotencyKey(scope.TenantID, scope.EventType, key)
	}
	return coretask.TenantIdempotencyKey(tenantID, key)
}

// bindingMayReplay is the defense-in-depth check on what a create returned
// to a Publish binding token: only a task of its own tenant and event type.
func bindingMayReplay(scope *authclaims.BindingScope, task *domain.Task) bool {
	return scope == nil || (task != nil && task.TenantID == scope.TenantID && string(task.Command) == scope.EventType)
}

// respondIdempotencyConflict answers 409 {"error":"idempotency_conflict"}
// with no task, records a bounded metric and writes one secret-free audit
// line (never the idempotency key, task ID, payload or token).
func respondIdempotencyConflict(c *gin.Context, tenantID string) {
	recordIdempotencyConflict(c, tenantID)
	c.AbortWithStatusJSON(http.StatusConflict, gin.H{errorField: codeIdempotencyConflict})
}

func recordIdempotencyConflict(c *gin.Context, tenantID string) {
	route := c.FullPath()
	if route == "" {
		route = unmatchedRoute
	}
	kind := conflictKindToken
	attrs := []any{"event", "codeq_idempotency_conflict", "route", route, "method", c.Request.Method, "tenantId", tenantID}
	if scope, ok := middleware.GetBindingScope(c); ok {
		kind = conflictKindBinding
		attrs = append(attrs, "topicId", scope.TopicID, "bindingUid", scope.UID)
	}
	if id := c.GetString("request_id"); id != "" {
		if len(id) > maxLoggedRequestID {
			id = id[:maxLoggedRequestID]
		}
		attrs = append(attrs, "requestId", id)
	}
	metrics.IdempotencyConflictTotal.WithLabelValues(route, kind).Inc()
	slog.Default().Warn("idempotency key refused", attrs...)
}
