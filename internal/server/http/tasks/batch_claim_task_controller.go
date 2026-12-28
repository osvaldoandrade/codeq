package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type batchClaimTaskController struct {
	svc    batchClaimer
	limits limits.Limits
}

// NewBatchClaimTaskController serves POST /tasks/claim/batch: one worker
// claims several tasks, at most declared.MaxClaimBatch.
func NewBatchClaimTaskController(svc batchClaimer, declared limits.Limits) *batchClaimTaskController {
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
	workerID, commands, err := claimant(c, req.Commands)
	if err != nil {
		respondError(c, err)
		return
	}

	tasks, claimErr := h.svc.ClaimManyTasks(c.Request.Context(), workerID, commands, req.LeaseSeconds, req.WaitSeconds, req.Count, middleware.GetTenantID(c))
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
	// One shard can fail after another gave tasks. These are leased to the caller, so
	// they are answered together with the reason there are not more.
	resp := gin.H{"tasks": tasks}
	if claimErr != nil {
		e := apierror.Item(c, claimErr)
		resp["error"], resp["message"] = e.Code, e.Message
	}
	c.JSON(http.StatusOK, resp)
}
