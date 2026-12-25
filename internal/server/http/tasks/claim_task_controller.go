package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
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
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, apierror.Body(err))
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
	task, ok, err := h.svc.ClaimTask(c.Request.Context(), claims.Subject, req.Commands, req.LeaseSeconds, req.WaitSeconds, middleware.GetTenantID(c))
	if err != nil {
		respondError(c, err)
		return
	}
	if !ok {
		c.Status(http.StatusNoContent)
		return
	}
	c.JSON(http.StatusOK, task)
}
