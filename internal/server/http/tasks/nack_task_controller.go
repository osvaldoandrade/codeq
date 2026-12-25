package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type nackController struct{ svc leaseHolder }

// NewNackController serves POST /tasks/:id/nack: the lease holder reports a failed attempt.
func NewNackController(svc leaseHolder) *nackController {
	return &nackController{svc}
}

type nackReq struct {
	DelaySeconds int    `json:"delaySeconds,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// Handle answers 200 with where the task went, or the error of a lease-holder
// operation: 404 task_not_found, 409 task_not_in_progress or 403
// not_lease_owner.
func (h *nackController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	var req nackReq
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
	delay, movedToDLQ, err := h.svc.NackTask(c.Request.Context(), taskID, claims.Subject, middleware.GetTenantID(c), req.DelaySeconds, req.Reason)
	if err != nil {
		respondError(c, err)
		return
	}
	respStatus := "requeued"
	if movedToDLQ {
		respStatus = "dlq"
	}
	c.JSON(http.StatusOK, gin.H{"status": respStatus, "delaySeconds": delay})
}
