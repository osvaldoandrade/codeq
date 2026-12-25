package subscriptions

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
)

// repoNotFound is the repositories' missing-subscription sentinel message.
const repoNotFound = "not-found"

type heartbeatSubscriptionController struct{ svc services.SubscriptionService }

// NewHeartbeatSubscriptionController serves POST
// /workers/subscriptions/:id/heartbeat: a worker keeps its subscription.
func NewHeartbeatSubscriptionController(svc services.SubscriptionService) *heartbeatSubscriptionController {
	return &heartbeatSubscriptionController{svc}
}

type heartbeatSubReq struct {
	TTLSeconds int `json:"ttlSeconds,omitempty"`
}

// Handle answers 200 with the new expiry, 404 when the tenant of the token
// has no such subscription, or 500. A subscription of another tenant
// answers as an unknown one does.
func (h *heartbeatSubscriptionController) Handle(c *gin.Context) {
	id := c.Param("id")
	var req heartbeatSubReq
	_ = c.ShouldBindJSON(&req)

	sub, err := h.svc.Heartbeat(c.Request.Context(), middleware.GetTenantID(c), id, req.TTLSeconds)
	if err != nil {
		status := http.StatusInternalServerError
		if err.Error() == repoNotFound {
			status = http.StatusNotFound
		}
		c.JSON(status, gin.H{errorKey: err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		keySubscription: sub.ID,
		keyExpiresAt:    sub.ExpiresAt,
	})
}
