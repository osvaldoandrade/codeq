package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type batchClaimTaskController struct {
	svc    taskClaimer
	limits limits.Limits
}

// NewBatchClaimTaskController serves POST /tasks/claim/batch: one worker
// claims several tasks, at most declared.MaxClaimBatch.
func NewBatchClaimTaskController(svc taskClaimer, declared limits.Limits) *batchClaimTaskController {
	return &batchClaimTaskController{svc, declared}
}

type batchClaimReq struct {
	Commands     []domain.Command `json:"commands,omitempty"`
	LeaseSeconds int              `json:"leaseSeconds,omitempty"`
	Count        int              `json:"count" binding:"required,min=1"`
}

func (h *batchClaimTaskController) Handle(c *gin.Context) {
	var req batchClaimReq
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, apierror.Body(err))
		return
	}
	if err := h.limits.ClaimBatch(req.Count); err != nil {
		respondError(c, err)
		return
	}

	claims, okClaims := middleware.GetWorkerClaims(c)
	if !okClaims || claims == nil {
		respondError(c, domain.ErrUnauthorized)
		return
	}

	// A wildcard grant never matches a reserved cf- command (ADR-0032 §4.8).
	grant := commandgrant.FromEventTypes(claims.EventTypes)
	if len(req.Commands) > 0 {
		if !grant.AllowsAll(req.Commands) {
			respondError(c, domain.ErrEventTypeNotAllowed)
			return
		}
	} else if !grant.Wildcard() {
		req.Commands = grant.Explicit()
	}

	tenantID := middleware.GetTenantID(c)
	var tasks []*domain.Task
	var claimErr error
	for range req.Count {
		task, ok, err := h.svc.ClaimTask(c.Request.Context(), claims.Subject, req.Commands, req.LeaseSeconds, 0, tenantID)
		if err != nil {
			claimErr = err
			break
		}
		if !ok {
			break
		}
		tasks = append(tasks, task)
	}

	if len(tasks) == 0 {
		// Nothing was claimed here, so a leadership change after the
		// route gate can still forward the whole request.
		if claimErr != nil {
			respondError(c, claimErr)
			return
		}
		c.Status(http.StatusNoContent)
		return
	}
	if releaseUnreceived(c, h.svc, tasks) {
		return
	}
	// The tasks claimed before a failure are leased to the caller, so they
	// are answered together with the reason there are not more.
	resp := gin.H{"tasks": tasks}
	if claimErr != nil {
		e := apierror.Item(c, claimErr)
		resp["error"], resp["message"] = e.Code, e.Message
	}
	c.JSON(http.StatusOK, resp)
}
