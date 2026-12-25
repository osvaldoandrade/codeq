package tasks

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type listTasksController struct{ svc queueInspector }

// NewListTasksController serves GET /admin/queues/:command/tasks: one page
// of the tasks in a queue state of the caller's tenant (ADR 0005).
func NewListTasksController(svc queueInspector) *listTasksController {
	return &listTasksController{svc}
}

// Handle validates the state, limit and cursor query parameters and answers
// 200 with a domain.TaskPage, or 400 for invalid input.
func (h *listTasksController) Handle(c *gin.Context) {
	cmd := strings.TrimSpace(c.Param("command"))
	if cmd == "" {
		respondError(c, errCommandRequired)
		return
	}
	state, err := domain.ParseQueueState(c.Query("state"))
	if err != nil {
		respondError(c, err)
		return
	}
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil {
			respondError(c, domain.ErrInvalidListLimit)
			return
		}
	}
	page, err := h.svc.ListTasks(c.Request.Context(), domain.Command(cmd), middleware.GetTenantID(c), state, limit, c.Query("cursor"))
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}
