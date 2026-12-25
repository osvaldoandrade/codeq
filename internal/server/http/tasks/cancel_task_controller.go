package tasks

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// taskWithdrawer is what the cancel route needs from the scheduler.
type taskWithdrawer interface {
	TaskToCancel(ctx context.Context, id string) (*domain.Task, error)
	CancelTask(ctx context.Context, cancel coretask.Cancel) (*domain.Task, error)
}

type cancelTaskController struct{ svc taskWithdrawer }

// NewCancelTaskController serves POST /tasks/:id/cancel: a producer withdraws a
// task it no longer wants (ADR 0019).
func NewCancelTaskController(svc taskWithdrawer) *cancelTaskController {
	return &cancelTaskController{svc}
}

type cancelReq struct {
	Reason string `json:"reason,omitempty"`
}

// Handle answers 200 with the task as it is then: CANCELLED, or in progress with
// cancelRequestedAt while its worker decides. A task the token may not read is
// 404 task_not_found, one whose command it may not create is 403
// event_type_not_allowed, and one that has completed or failed is 409
// task_already_finished. The reason is optional, and so is the body.
func (h *cancelTaskController) Handle(c *gin.Context) {
	var req cancelReq
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		respondError(c, apierror.Body(err))
		return
	}
	task, err := h.svc.TaskToCancel(c.Request.Context(), c.Param("id"))
	if err == nil && !taskVisible(c, task) {
		err = domain.ErrTaskNotFound
	}
	if err != nil {
		respondError(c, err)
		return
	}
	if !middleware.MayCancel(c, task.Command) {
		middleware.DenyReservedCancel(c, task.Command)
		return
	}
	task, err = h.svc.CancelTask(c.Request.Context(), coretask.Cancel{TaskID: task.ID, TenantID: task.TenantID, Command: task.Command, Reason: req.Reason})
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, task)
}
