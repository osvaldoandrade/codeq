package tasks

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ---------------- POST /admin/tasks/:id/requeue ----------------

type requeueTaskController struct{ svc queueOperator }

// NewRequeueTaskController serves POST /admin/tasks/:id/requeue, which moves
// a dead-lettered task of the caller's tenant back to its ready queue
// (ADR 0009).
func NewRequeueTaskController(svc queueOperator) *requeueTaskController {
	return &requeueTaskController{svc}
}

// Handle answers 200 with the requeued task, 404 when the task does not
// exist or belongs to another tenant, or 409 task_not_in_dlq when it is not
// dead-lettered.
func (h *requeueTaskController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	if _, err := visibleTask(c, h.svc, taskID); err != nil {
		respondError(c, err)
		return
	}
	task, err := h.svc.RequeueDLQTask(c.Request.Context(), taskID)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, task)
}

// ---------------- DELETE /admin/tasks/:id ----------------

type deleteTaskController struct{ svc queueOperator }

// NewDeleteTaskController serves DELETE /admin/tasks/:id, which removes a
// task of the caller's tenant that no worker holds (ADR 0009).
func NewDeleteTaskController(svc queueOperator) *deleteTaskController {
	return &deleteTaskController{svc}
}

// Handle answers 204 once the task is gone, 404 when it does not exist or
// belongs to another tenant, or 409 task_in_progress while a worker holds it.
func (h *deleteTaskController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	if _, err := visibleTask(c, h.svc, taskID); err != nil {
		respondError(c, err)
		return
	}
	if err := h.svc.DeleteTask(c.Request.Context(), taskID); err != nil {
		respondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// ---------------- POST /admin/queues/:command/dlq/requeue ----------------

type requeueDLQController struct{ svc queueOperator }

// NewRequeueDLQController serves POST /admin/queues/:command/dlq/requeue,
// which requeues up to ?limit= tasks of the caller tenant's dead-letter
// queue for the command (ADR 0009).
func NewRequeueDLQController(svc queueOperator) *requeueDLQController {
	return &requeueDLQController{svc}
}

// Handle answers 200 with {"requeued": n, "remaining": bool}, or 400 for a
// missing command or an invalid limit. A client drains the queue by repeating
// the call while remaining is true.
func (h *requeueDLQController) Handle(c *gin.Context) {
	cmd := strings.TrimSpace(c.Param("command"))
	if cmd == "" {
		respondError(c, errCommandRequired)
		return
	}
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		var err error
		if limit, err = strconv.Atoi(raw); err != nil {
			respondError(c, domain.ErrInvalidRequeueLimit)
			return
		}
	}
	out, err := h.svc.RequeueDLQ(c.Request.Context(), domain.Command(cmd), middleware.GetTenantID(c), limit)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}
