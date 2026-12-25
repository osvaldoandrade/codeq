// Package subscriptions serves the worker webhook-subscription HTTP API.
package subscriptions

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	errorKey        = "error"
	keySubscription = "subscriptionId"
	keyExpiresAt    = "expiresAt"
	// errEventTypeNotAllowed is the refusal the claim routes give a command
	// the token's grant does not cover.
	errEventTypeNotAllowed = "event type not allowed"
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
		c.JSON(http.StatusBadRequest, gin.H{errorKey: "invalid body"})
		return
	}
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		c.JSON(http.StatusUnauthorized, gin.H{errorKey: "missing worker claims"})
		return
	}
	eventTypes, ok := grantedEventTypes(commandgrant.FromEventTypes(claims.EventTypes), req.EventTypes)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{errorKey: errEventTypeNotAllowed})
		return
	}
	sub, err := h.svc.Create(c.Request.Context(), middleware.GetTenantID(c), req.CallbackURL, eventTypes, req.DeliveryMode, req.GroupID, req.TTLSeconds, req.MinIntervalSeconds)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{errorKey: err.Error()})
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
