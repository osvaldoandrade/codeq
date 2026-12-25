package subscriptions

import (
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
)

type heartbeatSubscriptionController struct{ svc services.SubscriptionService }

// NewHeartbeatSubscriptionController serves POST
// /workers/subscriptions/:id/heartbeat: a worker keeps its subscription.
func NewHeartbeatSubscriptionController(svc services.SubscriptionService) *heartbeatSubscriptionController {
	return &heartbeatSubscriptionController{svc}
}

type heartbeatSubReq struct {
	TTLSeconds int `json:"ttlSeconds,omitempty"`
}

// Handle answers 200 with the new expiry, or 404 when the tenant of the token
// has no such subscription. A subscription of another tenant answers as an
// unknown one does. The body is optional.
func (h *heartbeatSubscriptionController) Handle(c *gin.Context) {
	id := c.Param("id")
	var req heartbeatSubReq
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		leaderforward.WriteError(c, apierror.Body(err))
		return
	}

	sub, err := h.svc.Heartbeat(c.Request.Context(), middleware.GetTenantID(c), id, req.TTLSeconds)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		keySubscription: sub.ID,
		keyExpiresAt:    sub.ExpiresAt,
	})
}
