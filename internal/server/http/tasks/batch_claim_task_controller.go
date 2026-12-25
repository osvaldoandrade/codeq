package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/upcoming"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const maxBatchClaimSize = 10

type batchClaimTaskController struct{ svc taskClaimer }

// NewBatchClaimTaskController serves POST /tasks/claim/batch: one worker claims several tasks.
func NewBatchClaimTaskController(svc taskClaimer) *batchClaimTaskController {
	return &batchClaimTaskController{svc}
}

type batchClaimReq struct {
	Commands     []domain.Command `json:"commands,omitempty"`
	LeaseSeconds int              `json:"leaseSeconds,omitempty"`
	Count        int              `json:"count" binding:"required,min=1"`
}

func (h *batchClaimTaskController) Handle(c *gin.Context) {
	var req batchClaimReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if req.Count > maxBatchClaimSize {
		c.JSON(http.StatusBadRequest, gin.H{"error": "count exceeds maximum of 10"})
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

	tenantID := ""
	if v, ok := c.Get("tenantID"); ok {
		if tid, ok := v.(string); ok {
			tenantID = tid
		}
	}

	middleware.WarnUpcoming(c, upcoming.LeaseTooLong(req.LeaseSeconds))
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
		if claimErr != nil && maybeForwardLeader(c, claimErr) {
			return
		}
		if claimErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": claimErr.Error()})
			return
		}
		c.Status(http.StatusNoContent)
		return
	}
	resp := gin.H{"tasks": tasks}
	if claimErr != nil {
		resp["error"] = claimErr.Error()
	}
	c.JSON(http.StatusOK, resp)
}
