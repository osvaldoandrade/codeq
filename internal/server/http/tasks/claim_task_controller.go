package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/upcoming"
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
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	claims, okClaims := middleware.GetWorkerClaims(c)
	if !okClaims || claims == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing worker claims"})
		return
	}
	// A wildcard grant never matches a reserved cf- command (ADR-0032 §4.8).
	grant := commandgrant.FromEventTypes(claims.EventTypes)
	if len(req.Commands) > 0 {
		if !grant.AllowsAll(req.Commands) {
			c.JSON(http.StatusForbidden, gin.H{"error": "event type not allowed"})
			return
		}
	} else if !grant.Wildcard() {
		req.Commands = grant.Explicit()
	}
	// Extract tenant ID from the request context
	tenantID := ""
	if v, ok := c.Get("tenantID"); ok {
		if tid, ok := v.(string); ok {
			tenantID = tid
		}
	}

	middleware.WarnUpcoming(c, upcoming.LeaseTooLong(req.LeaseSeconds))
	task, ok, err := h.svc.ClaimTask(c.Request.Context(), claims.Subject, req.Commands, req.LeaseSeconds, req.WaitSeconds, tenantID)
	if err != nil {
		respondWriteError(c, err)
		return
	}
	if !ok {
		c.Status(http.StatusNoContent)
		return
	}
	c.JSON(http.StatusOK, task)
}
