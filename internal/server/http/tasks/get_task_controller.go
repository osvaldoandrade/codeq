package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type getTaskController struct{ svc taskReader }

// NewGetTaskController serves GET /tasks/:id.
func NewGetTaskController(svc taskReader) *getTaskController {
	return &getTaskController{svc}
}

// Handle answers 200 with the task, or 404 task_not_found.
func (h *getTaskController) Handle(c *gin.Context) {
	task, err := visibleTask(c, h.svc, c.Param("id"))
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, task)
}

// visibleTask reads a task for the caller. A task outside the token tenant
// (or binding command) is reported exactly like a missing one, so there is no
// existence oracle.
func visibleTask(c *gin.Context, svc taskReader, taskID string) (*domain.Task, error) {
	task, err := svc.GetTask(c.Request.Context(), taskID)
	if err == nil && !taskVisible(c, task) {
		err = domain.ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	return task, nil
}
