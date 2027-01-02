package differential

import (
	"context"
	"encoding/json"

	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// What the workers report over a stream is what their handlers return.

// holder returns a task that any of the workers has in hand.
func (c *clients) holder(id string) *handled {
	for _, s := range c.shifts {
		if h := c.inHands(s.as, id); h != nil {
			return h
		}
	}
	return nil
}

// inHands returns the task with an ID that a worker has got over a stream.
func (c *clients) inHands(as, id string) *handled {
	for _, s := range c.shifts {
		for _, h := range s.tasks {
			if s.as == as && h.task.ID == id && !h.ended {
				return h
			}
		}
	}
	return nil
}

// reportCall is what a handler does with its task. What it has no word for goes over HTTP,
// where the worker has the same name.
func (c *clients) reportCall(as, path, id, body string) call {
	h := c.inHands(as, id)
	if h == nil {
		return nil
	}
	if path == "/tasks/{id}/progress" {
		var b struct{ Progress json.RawMessage }
		if !strictly(body, &b) || len(b.Progress) == 0 {
			return nil
		}
		return func(ctx context.Context) (any, error) { return nil, h.task.ReportProgress(ctx, b.Progress) }
	}
	result, status, ok := endingOf(path, body)
	if !ok {
		return nil
	}
	return func(ctx context.Context) (any, error) {
		return map[string]string{statusField: status}, h.end(ctx, result)
	}
}

// endingOf returns what a handler returns to say the same as a request, and the status that the
// task has then, if it is known.
func endingOf(path, body string) (result workerclient.Result, status string, ok bool) {
	var b struct {
		Status, Error, Reason string
		Result                json.RawMessage
		DelaySeconds          int
		Backoff               bool
	}
	if body != "" && !strictly(body, &b) {
		return result, "", false
	}
	switch path + " " + b.Status {
	case "/tasks/{id}/result COMPLETED":
		return workerclient.Completed(object(b.Result)), b.Status, b.Error == ""
	case "/tasks/{id}/result FAILED":
		return workerclient.FailedWith(b.Error, object(b.Result)), b.Status, true
	case "/tasks/{id}/result CANCELLED":
		return workerclient.Cancelled(), b.Status, b.Result == nil
	case "/tasks/{id}/nack ":
		if !b.Backoff {
			return workerclient.Nack(b.DelaySeconds, b.Reason), "", true
		}
		return workerclient.NackWithBackoff(b.Reason), "", b.DelaySeconds == 0
	case "/tasks/{id}/defer ":
		return workerclient.Defer(b.DelaySeconds, b.Reason), "", true
	default:
		return result, "", false
	}
}

// object is the result of a handler, and nil when there is none.
func object(raw json.RawMessage) any {
	if raw == nil {
		return nil
	}
	return raw
}
