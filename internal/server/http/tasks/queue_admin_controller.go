package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
)

type queuesAdminController struct{ svc queueInspector }

// NewQueuesAdminController serves GET /admin/queues: the depth of every
// queue of the caller's tenant, or of every tenant for an operator.
func NewQueuesAdminController(svc queueInspector) *queuesAdminController {
	return &queuesAdminController{svc}
}

// Handle answers 200 with the queue counts of the tenant in the token. It
// reports queues of other tenants only to a request that the middleware let
// through for all of them.
func (h *queuesAdminController) Handle(c *gin.Context) {
	out, err := h.counts(c)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h *queuesAdminController) counts(c *gin.Context) (map[string]any, error) {
	if middleware.AllTenants(c) {
		return h.svc.AdminQueuesAllTenants(c.Request.Context())
	}
	return h.svc.AdminQueues(c.Request.Context(), middleware.GetTenantID(c))
}
