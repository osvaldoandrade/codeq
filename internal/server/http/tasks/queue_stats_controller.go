package tasks

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type queueStatsController struct{ svc queueInspector }

// NewQueueStatsController serves GET /admin/queues/:command: the counters of one queue.
func NewQueueStatsController(svc queueInspector) *queueStatsController {
	return &queueStatsController{svc}
}

func (h *queueStatsController) Handle(c *gin.Context) {
	cmd := strings.TrimSpace(c.Param("command"))
	if cmd == "" {
		c.JSON(http.StatusBadRequest, gin.H{errorField: errCommandRequired})
		return
	}
	out, err := h.svc.QueueStats(c.Request.Context(), domain.Command(cmd), middleware.GetTenantID(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, out)
}
