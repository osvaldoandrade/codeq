package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

type queuesAdminController struct{ svc queueInspector }

// NewQueuesAdminController serves GET /admin/queues: the depth of every queue.
func NewQueuesAdminController(svc queueInspector) *queuesAdminController {
	return &queuesAdminController{svc}
}

func (h *queuesAdminController) Handle(c *gin.Context) {
	out, err := h.svc.AdminQueues(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, out)
}
