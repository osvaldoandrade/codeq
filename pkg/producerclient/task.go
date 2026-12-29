package producerclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// ErrNotCompleted is what Result and WaitResult return, next to the record, for a
// task that has finished and did not complete.
var ErrNotCompleted = errors.New("producerclient: the task did not complete")

const (
	// longPoll is how long the server holds a request for a result that is not there
	// yet. Many proxies end a request that takes a minute.
	longPoll = 30 * time.Second
	// soon is a long poll that did not wait.
	soon = time.Second
)

// Get returns a task as it is now: domain.ErrTaskNotFound when the tenant has none
// with this ID.
func (c *Client) Get(ctx context.Context, taskID string) (*domain.Task, error) {
	ctx, returned, err := c.beginRead(ctx, taskID)
	if err != nil {
		return nil, named(err)
	}
	defer returned()
	task := &domain.Task{}
	if err := c.read(ctx, remote.Request{Path: pathOf(taskID)}, task); err != nil {
		return nil, named(err)
	}
	return task, nil
}

// Result returns the result of a task that has finished, and domain.ErrNotFound for
// one that has not. See WaitResult for a task that did not complete. A number in the
// Result of the record is a json.Number.
func (c *Client) Result(ctx context.Context, taskID string) (*domain.ResultRecord, error) {
	ctx, returned, err := c.beginRead(ctx, taskID)
	if err != nil {
		return nil, named(err)
	}
	defer returned()
	return finished(c.result(ctx, taskID, 0))
}

// WaitResult waits until a task has finished and returns its result, as Result does.
//
// A task that failed or was cancelled has finished as well. WaitResult then returns
// the record, whose Status, Error and Result say what happened, together with an
// error that matches ErrNotCompleted. So err is nil only for a task that is done.
func (c *Client) WaitResult(ctx context.Context, taskID string) (*domain.ResultRecord, error) {
	ctx, returned, err := c.beginRead(ctx, taskID)
	if err != nil {
		return nil, named(err)
	}
	defer returned()
	var pause remote.Backoff
	for {
		began := time.Now()
		record, err := c.result(ctx, taskID, longPoll)
		if !errors.Is(err, domain.ErrNotFound) {
			return finished(record, err)
		}
		if time.Since(began) > soon {
			pause.Reset()
			continue
		}
		if !pause.Wait(ctx, 0) {
			return nil, named(remote.Ended(ctx))
		}
	}
}

// finished returns the result of a task to the caller.
func finished(record *domain.ResultRecord, err error) (*domain.ResultRecord, error) {
	switch {
	case err != nil:
		return nil, named(err)
	case record.Status == domain.StatusCompleted:
		return record, nil
	case record.Error == "":
		return record, fmt.Errorf("%w: it is %s", ErrNotCompleted, record.Status)
	default:
		return record, fmt.Errorf("%w: it is %s: %s", ErrNotCompleted, record.Status, record.Error)
	}
}

// result asks for the result of a task, and lets the server wait for it.
func (c *Client) result(ctx context.Context, taskID string, wait time.Duration) (*domain.ResultRecord, error) {
	r := remote.Request{Path: pathOf(taskID) + "/result", Wait: wait}
	if wait > 0 {
		r.Query = url.Values{"waitSeconds": {strconv.Itoa(int(wait / time.Second))}}
	}
	var got struct {
		Result *domain.ResultRecord `json:"result"`
	}
	if err := c.read(ctx, r, &got); err != nil {
		return nil, err
	}
	if got.Result == nil {
		return nil, errors.New("the server has answered without a result")
	}
	return got.Result, nil
}

// beginRead begins a call that reads a task.
func (c *Client) beginRead(ctx context.Context, taskID string) (joined context.Context, returned func(), err error) {
	switch {
	case c.api == nil:
		return nil, nil, errors.New("Config.HTTPBaseURL is required to read a task")
	case !domain.ValidTaskID(taskID):
		return nil, nil, domain.ErrInvalidTaskID
	}
	return c.life.Begin(ctx)
}

func (c *Client) read(ctx context.Context, r remote.Request, v any) error {
	r.Method = http.MethodGet
	answer, err := c.api.Do(ctx, r)
	if err != nil {
		return err
	}
	return answer.Decode(v)
}

// Cancel withdraws a task and returns the status that it has then. One that waits
// ends CANCELLED at once. For one that a worker holds, the worker is told and
// decides: the task is still IN_PROGRESS, and WaitResult says how it ends. reason is
// for people and can be empty. A task that has completed or failed is refused with
// domain.ErrTaskAlreadyFinished.
func (c *Client) Cancel(ctx context.Context, taskID, reason string) (domain.TaskStatus, error) {
	if !domain.ValidTaskID(taskID) {
		return "", named(domain.ErrInvalidTaskID)
	}
	ctx, returned, err := c.life.Begin(ctx)
	if err != nil {
		return "", named(err)
	}
	defer returned()
	status, err := c.out.cancel(ctx, taskID, strings.ToValidUTF8(reason, "\uFFFD"))
	if err != nil {
		return "", named(err)
	}
	return status, nil
}

func pathOf(taskID string) string { return tasksPath + "/" + url.PathEscape(taskID) }
