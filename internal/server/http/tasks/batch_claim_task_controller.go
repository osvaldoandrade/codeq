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
	WaitSeconds  int              `json:"waitSeconds,omitempty"`
	Count        int              `json:"count" binding:"required,min=1"`
}

// Handle waits for the first task as a single claim does, and then takes what is
// there.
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
	commands := grant.ForClaim(req.Commands)
	if !grant.AllowsAll(commands) {
		respondError(c, domain.ErrEventTypeNotAllowed)
		return
	}

	tenantID, wait := middleware.GetTenantID(c), req.WaitSeconds
	var tasks []*domain.Task
	var claimErr error
	for range req.Count {
		task, ok, err := h.svc.ClaimTask(c.Request.Context(), claims.Subject, commands, req.LeaseSeconds, wait, tenantID)
		if err != nil {
			claimErr = err
			break
		}
		if !ok {
			break
		}
		tasks, wait = append(tasks, task), 0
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
