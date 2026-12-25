package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type deferController struct{ svc leaseHolder }

// NewDeferController serves POST /tasks/:id/defer: the lease holder gives back
// a task it did not run, and the delivery does not count (ADR 0016).
func NewDeferController(svc leaseHolder) *deferController {
	return &deferController{svc}
}

type deferReq struct {
	DelaySeconds int    `json:"delaySeconds,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// deferResp has the status "deferred" when the delivery was undone. A task
// that has used up its deferrals is nacked instead and has the status of a
// nack.
type deferResp struct {
	Status       string `json:"status"`
	DelaySeconds int    `json:"delaySeconds"`
	Deferrals    int    `json:"deferrals"`
}

// Handle answers 200 with what became of the task, or the error of a
// lease-holder operation: 404 task_not_found, 409 task_not_in_progress or 403
// not_lease_owner.
func (h *deferController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	var req deferReq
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
	returned, err := h.svc.DeferTask(c.Request.Context(), taskID, claims.Subject, middleware.GetTenantID(c), req.DelaySeconds, req.Reason)
	if err != nil {
		respondError(c, err)
		return
	}
	resp := deferResp{Status: returnedStatus(returned), DelaySeconds: returned.DelaySeconds, Deferrals: returned.Deferrals()}
	if returned.Deferred {
		resp.Status = "deferred"
	}
	c.JSON(http.StatusOK, resp)
}
