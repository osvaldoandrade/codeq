package tasks

import (
	"context"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Reasons of the binding-denial metric.
const (
	reasonEventType = "event_type_not_allowed"
	reasonWebhook   = "webhook_not_allowed"
	reasonNotOwner  = "not_owner"
)

// publishDenial returns the error and the metric reason when a Publish
// binding must not enqueue the task, or nil when it may. The command must
// equal the token's single event type and webhooks are refused outright
// (platform ADR-0022 C1.2).
func publishDenial(scope *authclaims.BindingScope, cmd domain.Command, webhook string) (*domain.Error, string) {
	if string(cmd) != scope.EventType {
		return domain.ErrEventTypeNotAllowed, reasonEventType
	}
	if webhook != "" {
		return domain.ErrWebhookNotAllowed, reasonWebhook
	}
	return nil, ""
}

// bindingOwnsTask applies the strict Subscribe-binding owner rule: the task
// belongs to the token tenant and command and is leased to the token subject.
// Unlike the legacy result path, an empty WorkerID never matches.
func bindingOwnsTask(scope *authclaims.BindingScope, task *domain.Task) bool {
	return task != nil &&
		task.TenantID == scope.TenantID &&
		string(task.Command) == scope.EventType &&
		task.WorkerID != "" &&
		task.WorkerID == scope.Subject
}

type taskLookup func(ctx context.Context, id string) *domain.Task

// denyUnlessBindingOwner refuses a binding-scoped worker request for a task
// it does not own. Missing and foreign tasks give the same not_lease_owner so
// the route is not an existence oracle. Other token kinds pass unchanged.
func denyUnlessBindingOwner(c *gin.Context, taskID string, lookup taskLookup) bool {
	scope, ok := middleware.GetBindingScope(c)
	if !ok {
		return false
	}
	if bindingOwnsTask(scope, lookup(c.Request.Context(), taskID)) {
		return false
	}
	middleware.DenyBinding(c, scope, domain.ErrNotLeaseOwner, reasonNotOwner)
	return true
}

func schedulerLookup(get func(ctx context.Context, id string) (*domain.Task, error)) taskLookup {
	return func(ctx context.Context, id string) *domain.Task {
		task, err := get(ctx, id)
		if err != nil {
			return nil
		}
		return task
	}
}

func resultsLookup(get func(ctx context.Context, id string) (*domain.ResultRecord, *domain.Task, error)) taskLookup {
	return func(ctx context.Context, id string) *domain.Task {
		_, task, _ := get(ctx, id)
		return task
	}
}
