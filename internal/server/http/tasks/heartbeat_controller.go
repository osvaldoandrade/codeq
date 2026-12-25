package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/upcoming"
)

type heartbeatController struct{ svc leaseHolder }

// NewHeartbeatController serves POST /tasks/:id/heartbeat: the lease holder extends its lease.
func NewHeartbeatController(svc leaseHolder) *heartbeatController {
	return &heartbeatController{svc}
}

type hbReq struct {
	ExtendSeconds int `json:"extendSeconds,omitempty"`
}

func (h *heartbeatController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	var req hbReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing worker claims"})
		return
	}
	if denyUnlessBindingOwner(c, taskID, schedulerLookup(h.svc.GetTask)) {
		return
	}
	middleware.WarnUpcoming(c, upcoming.LeaseTooLong(req.ExtendSeconds))
	if err := h.svc.Heartbeat(c.Request.Context(), taskID, claims.Subject, middleware.GetTenantID(c), req.ExtendSeconds); err != nil {
		if maybeForwardLeader(c, err) {
			return
		}
		status := http.StatusInternalServerError
		if err.Error() == "not-owner" {
			status = http.StatusForbidden
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
