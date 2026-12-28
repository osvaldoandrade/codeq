package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type queuesAdminController struct{ svc queueInspector }

// formatList is the format of the listing of queues that v0.9.0 always answers
// with. Until then a request has to name it.
const formatList = "list"

var (
	errUnknownFormat = domain.ErrInvalidRequest.Withf("invalid 'format' (use '%s')", formatList)
	errPagesOfCounts = domain.ErrInvalidRequest.Withf("'limit' and 'cursor' need 'format=%s'", formatList)
)

// NewQueuesAdminController serves GET /admin/queues: the queues of the caller's
// tenant, or those of every tenant for an operator.
func NewQueuesAdminController(svc queueInspector) *queuesAdminController {
	return &queuesAdminController{svc}
}

// Handle answers 200 with a domain.QueuePage when the request asks for a list, and
// otherwise with a number of tasks for each queue and state. It shows the queues of
// other tenants only to a request that the middleware let through for all of them.
func (h *queuesAdminController) Handle(c *gin.Context) {
	out, err := h.queues(c)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (h *queuesAdminController) queues(c *gin.Context) (any, error) {
	limit, err := limitParam(c)
	if err != nil {
		return nil, err
	}
	cursor := c.Query("cursor")
	switch c.Query("format") {
	case formatList:
		return h.svc.ListQueues(c.Request.Context(), domain.QueueQuery{
			TenantID: middleware.GetTenantID(c), AllTenants: middleware.AllTenants(c), Limit: limit, Cursor: cursor,
		})
	case "":
		if limit != 0 || cursor != "" {
			return nil, errPagesOfCounts
		}
		return h.counts(c)
	default:
		return nil, errUnknownFormat
	}
}

func (h *queuesAdminController) counts(c *gin.Context) (map[string]any, error) {
	if middleware.AllTenants(c) {
		return h.svc.AdminQueuesAllTenants(c.Request.Context())
	}
	return h.svc.AdminQueues(c.Request.Context(), middleware.GetTenantID(c))
}
