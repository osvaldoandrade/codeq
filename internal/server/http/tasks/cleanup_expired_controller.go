package tasks

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type cleanupExpiredController struct{ svc queueOperator }

// NewCleanupExpiredController serves POST /admin/tasks/cleanup: remove the
// finished tasks of the caller's tenant that are past retention.
func NewCleanupExpiredController(svc queueOperator) *cleanupExpiredController {
	return &cleanupExpiredController{svc}
}

type cleanupReq struct {
	Limit  int    `json:"limit,omitempty"`  // default: 1000
	Before string `json:"before,omitempty"` // RFC3339; default: now
}

// keyBefore names the cutoff in the request and in the answer.
const keyBefore = "before"

// Handle answers 200 with the number of tasks removed, 400 for a `before`
// that is not RFC3339 or lies in the future, or 500. Both parameters are
// optional. Only finished tasks of the tenant in the token are removed. A
// follower forwards the call to the leader, like every other write.
func (h *cleanupExpiredController) Handle(c *gin.Context) {
	var req cleanupReq
	_ = c.ShouldBindJSON(&req) // both parameters are optional

	before := time.Now().UTC()
	if req.Before != "" {
		t, err := time.Parse(time.RFC3339, req.Before)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{errorField: "invalid 'before' (use RFC3339)"})
			return
		}
		before = t
	}

	deleted, err := h.svc.CleanupExpired(c.Request.Context(), middleware.GetTenantID(c), req.Limit, before)
	switch {
	case maybeForwardLeader(c, err):
	case errors.Is(err, domain.ErrCleanupBeforeInFuture):
		c.JSON(http.StatusBadRequest, gin.H{errorField: domain.ErrCleanupBeforeInFuture.Message})
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{errorField: err.Error()})
	default:
		c.JSON(http.StatusOK, gin.H{
			"deleted": deleted,
			keyBefore: before.Format(time.RFC3339),
			"limit":   req.Limit,
		})
	}
}
