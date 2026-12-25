package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
)

type abandonController struct{ svc leaseHolder }

// NewAbandonController serves POST /tasks/:id/abandon: the lease holder gives the task back.
func NewAbandonController(svc leaseHolder) *abandonController {
	return &abandonController{svc}
}

func (h *abandonController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing worker claims"})
		return
	}
	if denyUnlessBindingOwner(c, taskID, schedulerLookup(h.svc.GetTask)) {
		return
	}
	if err := h.svc.Abandon(c.Request.Context(), taskID, claims.Subject, middleware.GetTenantID(c)); err != nil {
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
	c.JSON(http.StatusOK, gin.H{"status": "requeued"})
}
