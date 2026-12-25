package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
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
	// Retryable false dead-letters the task at once. Absent means true.
	Retryable *bool `json:"retryable,omitempty"`
	// Backoff leaves the delay to the server. DelaySeconds must then be
	// absent or 0.
	Backoff bool `json:"backoff,omitempty"`
}

// Handle answers 200 with where the task went and the delay that was applied, or
// the error of a lease-holder operation: 404 task_not_found, 409
// task_not_in_progress or 403 not_lease_owner.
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
	returned, err := h.svc.NackTask(c.Request.Context(), taskID, claims.Subject, middleware.GetTenantID(c), coretask.Nack{
		DelaySeconds: req.DelaySeconds,
		Backoff:      req.Backoff,
		NotRetryable: req.Retryable != nil && !*req.Retryable,
		Reason:       req.Reason,
	})
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, nackResp{Status: returnedStatus(returned), DelaySeconds: returned.DelaySeconds})
}

type nackResp struct {
	Status       string `json:"status"`
	DelaySeconds int    `json:"delaySeconds"`
}

// returnedStatus names where a task that was given back is now: "requeued",
// "dlq" when it was dead-lettered, or "cancelled" when somebody had asked to
// cancel it and it has ended.
func returnedStatus(returned coretask.Returned) string {
	switch {
	case returned.DeadLettered:
		return "dlq"
	case returned.Cancelled:
		return "cancelled"
	default:
		return "requeued"
	}
}
