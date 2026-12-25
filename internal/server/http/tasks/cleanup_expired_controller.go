package tasks

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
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

// Names of the parameters, repeated in the answer.
const (
	keyBefore = "before"
	keyLimit  = "limit"
)

// Handle answers 200 with the number of tasks removed, or 400 for a `before`
// that is not RFC3339 or lies in the future. Both parameters are optional,
// and so is the body. Only finished tasks of the tenant in the token are
// removed. A follower forwards the call to the leader, like every other write.
func (h *cleanupExpiredController) Handle(c *gin.Context) {
	var req cleanupReq
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		respondError(c, apierror.Body(err))
		return
	}

	before := time.Now().UTC()
	if req.Before != "" {
		t, err := time.Parse(time.RFC3339, req.Before)
		if err != nil {
			respondError(c, errInvalidBefore)
			return
		}
		before = t
	}

	deleted, err := h.svc.CleanupExpired(c.Request.Context(), middleware.GetTenantID(c), req.Limit, before)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"deleted": deleted,
		keyBefore: before.Format(time.RFC3339),
		keyLimit:  req.Limit,
	})
}
