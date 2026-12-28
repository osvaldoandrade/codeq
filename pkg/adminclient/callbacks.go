package adminclient

import (
	"context"
	"iter"
	"net/http"
	"time"
)

const callbacksPath = "/v1/codeq/admin/callbacks"

// Callback is a callback that has not arrived at the webhook of its task.
type Callback struct {
	// ID is that of the event, which the receiver gets too.
	ID string `json:"id"`
	// Type is task.completed, task.failed, task.dead_lettered, task.cancelled or
	// task.expired.
	Type string `json:"type"`
	// State is pending or failed.
	State   string `json:"state"`
	TaskID  string `json:"taskId"`
	Command string `json:"command"`
	Webhook string `json:"webhook"`
	// OccurredAt is when the task ended.
	OccurredAt time.Time `json:"occurredAt"`
	// Attempts counts all attempts, also those before RedeliverCallback.
	Attempts int `json:"attempts"`
	// LastAttemptAt is when the last attempt failed, and nil before the first one.
	LastAttemptAt *time.Time `json:"lastAttemptAt,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
	// NextAttemptAt is when a pending callback is tried again.
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
}

// CallbackQuery selects callbacks.
type CallbackQuery struct {
	// State is required: pending, for the ones that are still tried, or failed.
	State  string
	Limit  int
	Cursor string
}

// CallbackPage is one page of callbacks. NextCursor is empty on the last one.
type CallbackPage struct {
	Callbacks  []*Callback `json:"callbacks"`
	NextCursor string      `json:"nextCursor,omitempty"`
}

// ListCallbacks returns one page of the callbacks that have not arrived.
func (c *Client) ListCallbacks(ctx context.Context, q CallbackQuery) (*CallbackPage, error) {
	return fetch[CallbackPage](ctx, c, request(http.MethodGet, callbacksPath).where("state", q.State).page(q.Limit, q.Cursor))
}

// Callbacks walks over the callbacks that have not arrived.
func (c *Client) Callbacks(ctx context.Context, q CallbackQuery) iter.Seq2[*Callback, error] {
	return walk(q.Cursor, func(cursor string) ([]*Callback, string, error) {
		at := q
		at.Cursor = cursor
		page, err := c.ListCallbacks(ctx, at)
		if err != nil {
			return nil, "", err
		}
		return page.Callbacks, page.NextCursor, nil
	})
}

// RedeliverCallback has a failed callback tried again, and returns before the attempt is
// made. A pending one goes on as it was. One that has arrived, or whose task is gone, is
// refused with domain.ErrNotFound.
func (c *Client) RedeliverCallback(ctx context.Context, id string) error {
	return c.do(ctx, request(http.MethodPost, callbacksPath+"/{id}/redeliver", id), nil)
}
