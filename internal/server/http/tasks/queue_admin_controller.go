package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type queuesAdminController struct{ svc queueInspector }

// NewQueuesAdminController serves GET /admin/queues: the queues of the caller's
// tenant, or those of every tenant for an operator.
func NewQueuesAdminController(svc queueInspector) *queuesAdminController {
	return &queuesAdminController{svc}
}

// Handle validates the limit and cursor query parameters and answers 200 with a
// domain.QueuePage. It shows the queues of other tenants only to a request that the
// middleware let through for all of them.
func (h *queuesAdminController) Handle(c *gin.Context) {
	limit, err := limitParam(c)
	if err != nil {
		respondError(c, err)
		return
	}
	page, err := h.svc.ListQueues(c.Request.Context(), domain.QueueQuery{
		TenantID: middleware.GetTenantID(c), AllTenants: middleware.AllTenants(c), Limit: limit, Cursor: c.Query("cursor"),
	})
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}
