package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
)

type queuesAdminController struct{ svc queueInspector }

// NewQueuesAdminController serves GET /admin/queues: the depth of every
// queue of the caller's tenant.
func NewQueuesAdminController(svc queueInspector) *queuesAdminController {
	return &queuesAdminController{svc}
}

// Handle answers 200 with the queue counts of the tenant in the token, or
// 500. It reports no queue of another tenant.
func (h *queuesAdminController) Handle(c *gin.Context) {
	out, err := h.svc.AdminQueues(c.Request.Context(), middleware.GetTenantID(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{errorField: err.Error()})
		return
	}
	c.JSON(http.StatusOK, out)
}
