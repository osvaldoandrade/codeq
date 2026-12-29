package adminclient

import (
	"context"
	"net/http"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	taskPath      = "/v1/codeq/tasks/{id}"
	adminTaskPath = "/v1/codeq/admin/tasks/{id}"
)

// because is the body of a request that can say why it is made.
type because struct {
	Reason string `json:"reason,omitempty"`
}

// taskRequest is request for a route of a task.
func taskRequest(method, path, id string) call {
	r := request(method, path, id)
	if !domain.ValidTaskID(id) {
		r.err = domain.ErrInvalidTaskID
	}
	return r
}

// GetTask returns a task as it is now, or domain.ErrTaskNotFound.
func (c *Client) GetTask(ctx context.Context, id string) (*domain.Task, error) {
	return fetch[domain.Task](ctx, c, taskRequest(http.MethodGet, taskPath, id))
}

// CancelTask withdraws a task and returns it. One that waits is cancelled then. For one
// that a worker holds, the worker is told and decides how the task ends. reason is for
// people and can be empty. A task that has completed or failed is refused with
// domain.ErrTaskAlreadyFinished.
func (c *Client) CancelTask(ctx context.Context, id, reason string) (*domain.Task, error) {
	return fetch[domain.Task](ctx, c, taskRequest(http.MethodPost, taskPath+"/cancel", id).with(because{reason}))
}

// RequeueTask makes a dead-lettered task ready again, with its attempts at zero. Any
// other task is refused with domain.ErrTaskNotInDLQ.
func (c *Client) RequeueTask(ctx context.Context, id string) (*domain.Task, error) {
	return fetch[domain.Task](ctx, c, taskRequest(http.MethodPost, adminTaskPath+"/requeue", id))
}

// DeleteTask removes a task and its result. One that a worker holds is refused with
// domain.ErrTaskInProgress.
func (c *Client) DeleteTask(ctx context.Context, id string) error {
	return c.do(ctx, taskRequest(http.MethodDelete, adminTaskPath, id), nil)
}

// CleanupTasks removes finished tasks whose retention ended before a time, and
// returns how many. The server does this by itself, so it is for a full disk. The
// zero time means now. One call removes limit of them at most, and 0 means 1000.
// Repeat it until it removes none.
func (c *Client) CleanupTasks(ctx context.Context, before time.Time, limit int) (deleted int, err error) {
	var body struct {
		Before time.Time `json:"before,omitzero"`
		Limit  int       `json:"limit,omitempty"`
	}
	body.Before, body.Limit = before, limit
	var removed struct {
		Deleted int `json:"deleted"`
	}
	err = c.do(ctx, request(http.MethodPost, "/v1/codeq/admin/tasks/cleanup").with(body).bulk(), &removed)
	return removed.Deleted, err
}
