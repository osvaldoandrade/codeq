// Package subscriptions serves the worker webhook-subscription HTTP API.
package subscriptions

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	keySubscription = "subscriptionId"
	keyExpiresAt    = "expiresAt"
)

type createSubscriptionController struct{ svc services.SubscriptionService }

// NewCreateSubscriptionController serves POST /workers/subscriptions: a
// worker asks to be called back when tasks it may claim become ready.
func NewCreateSubscriptionController(svc services.SubscriptionService) *createSubscriptionController {
	return &createSubscriptionController{svc}
}

type createSubscriptionReq struct {
	CallbackURL        string           `json:"callbackUrl" binding:"required"`
	EventTypes         []domain.Command `json:"eventTypes,omitempty"`
	TTLSeconds         int              `json:"ttlSeconds,omitempty"`
	DeliveryMode       string           `json:"deliveryMode,omitempty"`
	GroupID            string           `json:"groupId,omitempty"`
	MinIntervalSeconds int              `json:"minIntervalSeconds,omitempty"`
}

// Handle answers 200 with the subscription ID and its expiry, 400 for an
// invalid body, 401 without worker claims, or 403 when the subscription
// names an event type the token may not claim. The subscription belongs to
// the tenant of the token: only tasks of that tenant notify it.
func (h *createSubscriptionController) Handle(c *gin.Context) {
	var req createSubscriptionReq
	if err := c.ShouldBindJSON(&req); err != nil {
		leaderforward.WriteError(c, apierror.Body(err))
		return
	}
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		leaderforward.WriteError(c, domain.ErrUnauthorized)
		return
	}
	eventTypes, ok := grantedEventTypes(commandgrant.FromEventTypes(claims.EventTypes), req.EventTypes)
	if !ok {
		leaderforward.WriteError(c, domain.ErrEventTypeNotAllowed)
		return
	}
	sub, err := h.svc.Create(c.Request.Context(), middleware.GetTenantID(c), req.CallbackURL, eventTypes, req.DeliveryMode, req.GroupID, req.TTLSeconds, req.MinIntervalSeconds)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		keySubscription: sub.ID,
		keyExpiresAt:    sub.ExpiresAt,
	})
}

// grantedEventTypes applies the token's command grant to the event types a
// subscription asks for, with the rule of the claim routes: a subscription
// is a standing request to be told about tasks the worker may claim, so it
// covers no command a claim would be refused. Requested types must all be
// granted (a wildcard never covers a reserved cf- command). Without
// requested types a wildcard token keeps the service default, which names
// no reserved command, and any other token subscribes to the commands its
// grant names; a grant that names none has nothing to subscribe to.
func grantedEventTypes(grant commandgrant.Grant, requested []domain.Command) ([]domain.Command, bool) {
	if len(requested) > 0 {
		return requested, grant.AllowsAll(requested)
	}
	if grant.Wildcard() {
		return nil, true
	}
	named := grant.Explicit()
	return named, len(named) > 0
}
