package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type heartbeatController struct{ svc leaseHolder }

// NewHeartbeatController serves POST /tasks/:id/heartbeat: the lease holder extends its lease.
func NewHeartbeatController(svc leaseHolder) *heartbeatController {
	return &heartbeatController{svc}
}

type hbReq struct {
	ExtendSeconds int `json:"extendSeconds,omitempty"`
}

// Handle answers 200, or the error of a lease-holder operation: 404
// task_not_found, 409 task_not_in_progress or 403 not_lease_owner.
func (h *heartbeatController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	var req hbReq
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, apierror.Body(err))
		return
	}
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		respondError(c, domain.ErrUnauthorized)
		return
	}
	if denyUnlessBindingOwner(c, taskID, schedulerLookup(h.svc.GetTask)) {
		return
	}
	if err := h.svc.Heartbeat(c.Request.Context(), taskID, claims.Subject, middleware.GetTenantID(c), req.ExtendSeconds); err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
