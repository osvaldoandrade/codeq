package tasks

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type claimTaskController struct{ svc taskClaimer }

// NewClaimTaskController serves POST /tasks/claim: a worker claims one task.
func NewClaimTaskController(svc taskClaimer) *claimTaskController {
	return &claimTaskController{svc}
}

type claimReq struct {
	Commands     []domain.Command `json:"commands,omitempty"`
	LeaseSeconds int              `json:"leaseSeconds,omitempty"`
	WaitSeconds  int              `json:"waitSeconds,omitempty"`
}

func (h *claimTaskController) Handle(c *gin.Context) {
	var req claimReq
	if err := bindOptional(c, &req); err != nil {
		respondError(c, err)
		return
	}
	workerID, commands, err := claimant(c, req.Commands)
	if err != nil {
		respondError(c, err)
		return
	}
	task, ok, err := h.svc.ClaimTask(c.Request.Context(), workerID, commands, req.LeaseSeconds, req.WaitSeconds, middleware.GetTenantID(c))
	if err != nil {
		respondError(c, err)
		return
	}
	if !ok {
		c.Status(http.StatusNoContent)
		return
	}
	if releaseUnreceived(c, h.svc, []*domain.Task{task}) {
		return
	}
	c.JSON(http.StatusOK, task)
}

// claimant returns the worker that claims and the commands it claims tasks of. Its token
// must grant every one of them, and a wildcard never matches a reserved cf- command
// (ADR-0032 §4.8). authclaims.Grant says what the token grants, as it does on the worker
// stream.
func claimant(c *gin.Context, requested []domain.Command) (workerID string, commands []domain.Command, err error) {
	workerID, ok := middleware.GetWorkerID(c)
	claims, _ := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		return "", nil, domain.ErrUnauthorized
	}
	grant := authclaims.Grant(claims)
	commands = grant.ForClaim(requested)
	if !grant.AllowsAll(commands) {
		return "", nil, domain.ErrEventTypeNotAllowed
	}
	return workerID, commands, nil
}

// releaseUnreceived gives the claimed tasks back when the caller stopped
// waiting before they could be answered, and reports whether it did. A claim
// commits before its answer is written, so without this the tasks would stay
// hidden until their leases ran out, and that would count as a delivery
// (ADR 0016). An answer lost after this point is left to the lease.
func releaseUnreceived(c *gin.Context, svc claimReleaser, claimed []*domain.Task) bool {
	ctx := c.Request.Context()
	if ctx.Err() == nil {
		return false
	}
	svc.ReleaseClaims(ctx, claimed)
	respondError(c, context.Canceled)
	return true
}
