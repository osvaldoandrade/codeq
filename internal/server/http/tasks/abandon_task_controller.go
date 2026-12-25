package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type abandonController struct{ svc leaseHolder }

// NewAbandonController serves POST /tasks/:id/abandon: the lease holder gives the task back.
func NewAbandonController(svc leaseHolder) *abandonController {
	return &abandonController{svc}
}

// Handle answers 200 with where the task went, or the error of a lease-holder
// operation: 404 task_not_found, 409 task_not_in_progress or 403
// not_lease_owner.
func (h *abandonController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		respondError(c, domain.ErrUnauthorized)
		return
	}
	if denyUnlessBindingOwner(c, taskID, schedulerLookup(h.svc.GetTask)) {
		return
	}
	returned, err := h.svc.Abandon(c.Request.Context(), taskID, claims.Subject, middleware.GetTenantID(c))
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, abandonResp{Status: returnedStatus(returned)})
}

type abandonResp struct {
	Status string `json:"status"`
}
