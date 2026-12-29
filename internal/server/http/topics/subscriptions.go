package topics

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
)

// subscriptionParam is the name of the subscription in the path.
const subscriptionParam = "name"

// SubscriptionService is the transport-owned use-case boundary for the
// subscriptions of topics.
type SubscriptionService interface {
	Upsert(ctx context.Context, tenantID, topicName, name string, policy queuetopic.Policy, filter *queuetopic.Filter) (stored queuetopic.Subscription, created bool, err error)
	Get(ctx context.Context, tenantID, topicName, name string) (queuetopic.Subscription, error)
	List(ctx context.Context, tenantID, topicName string, limit int, cursor string) (queuetopic.SubscriptionPage, error)
	Delete(ctx context.Context, tenantID, topicName, name, by string, purge bool) error
}

// SubscriptionHandler translates the subscription use cases to HTTP (ADR 0025).
type SubscriptionHandler struct {
	service SubscriptionService
}

// NewSubscriptionHandler builds the handler of the subscription routes.
func NewSubscriptionHandler(service SubscriptionService) *SubscriptionHandler {
	return &SubscriptionHandler{service: service}
}

// subscriptionBody is the body of a PUT: the policy of the subscription's queue,
// with the fields a topic has, and next to them the filter.
type subscriptionBody struct {
	queuetopic.Policy
	Filter *queuetopic.Filter `json:"filter"`
}

// Upsert handles an idempotent PUT: 201 for a new subscription and 200 for a
// change or an identical replay.
func (h *SubscriptionHandler) Upsert(c *gin.Context) {
	noteTarget(c)
	var body subscriptionBody
	if err := decodeBody(c, &body); err != nil {
		leaderforward.WriteError(c, apierror.Body(err))
		return
	}
	stored, created, err := h.service.Upsert(c.Request.Context(), middleware.GetTenantID(c), c.Param(topicParam), c.Param(subscriptionParam), body.Policy, body.Filter)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, stored)
}

// Get handles the lookup of one subscription.
func (h *SubscriptionHandler) Get(c *gin.Context) {
	sub, err := h.service.Get(c.Request.Context(), middleware.GetTenantID(c), c.Param(topicParam), c.Param(subscriptionParam))
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, sub)
}

// List handles GET of one page of the subscriptions of a topic, in the order of
// their names.
func (h *SubscriptionHandler) List(c *gin.Context) {
	page, err := h.page(c)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

func (h *SubscriptionHandler) page(c *gin.Context) (queuetopic.SubscriptionPage, error) {
	limit, cursor, err := pageParams(c)
	if err != nil {
		return queuetopic.SubscriptionPage{}, err
	}
	return h.service.List(c.Request.Context(), middleware.GetTenantID(c), c.Param(topicParam), limit, cursor)
}

// Delete removes a subscription, and with purge=true the tasks that wait in its
// queue. Like the deletion of a topic it has to be asked for explicitly, and it
// answers 204 for a subscription that does not exist too.
func (h *SubscriptionHandler) Delete(c *gin.Context) {
	noteTarget(c)
	if c.Query("deletionPolicy") != "Delete" {
		leaderforward.WriteError(c, errDeletionPolicy)
		return
	}
	if err := h.service.Delete(c.Request.Context(), middleware.GetTenantID(c), c.Param(topicParam), c.Param(subscriptionParam), middleware.Subject(c), middleware.Purges(c)); err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// noteTarget names the target of a change for the audit trail: the command of the
// subscription's queue. The purges and the pauses of the queue have the same one.
func noteTarget(c *gin.Context) {
	command := queuetopic.SubscriptionCommand(c.Param(topicParam), c.Param(subscriptionParam))
	audit.FromContext(c.Request.Context()).Target(string(command))
}
