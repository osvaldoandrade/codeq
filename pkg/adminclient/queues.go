package adminclient

import (
	"context"
	"iter"
	"net/http"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	queuesPath = "/v1/codeq/admin/queues"
	queuePath  = queuesPath + "/{command}"
	// metadataPrefix begins the parameters that select tasks by their metadata.
	metadataPrefix = "metadata."
)

// QueueQuery selects a page of the queues.
type QueueQuery struct {
	// AllTenants asks for the queues of every tenant. It needs the scope
	// codeq:operator, and the server looks at every queue that it stores.
	AllTenants bool
	Limit      int
	Cursor     string
}

// QueuePage is one page of queues. NextCursor is empty on the last one.
type QueuePage struct {
	Queues     []*domain.QueueStats `json:"queues"`
	NextCursor string               `json:"nextCursor,omitempty"`
}

// TaskQuery selects the tasks of a queue.
type TaskQuery struct {
	// State is required.
	State domain.QueueState
	// Metadata selects the tasks whose metadata have all of these pairs.
	Metadata map[string]string
	Limit    int
	Cursor   string
}

// ListQueues returns one page of the queues in the order of their names, which are in
// lower case. A queue is there while it has a task that waits, runs or is
// dead-lettered, and while it is paused.
func (c *Client) ListQueues(ctx context.Context, q QueueQuery) (*QueuePage, error) {
	// A server of v0.8.0 lists its queues only in this format. Later ones do not look at it.
	r := request(http.MethodGet, queuesPath).where("format", "list").where("allTenants", flag(q.AllTenants)).page(q.Limit, q.Cursor)
	r.Wait = bulkTime
	page, err := fetch[QueuePage](ctx, c, r)
	if err == nil && page.Queues == nil {
		// An older server does not know the format, and answers with something else.
		return nil, named(domain.ErrFeatureUnavailable.Withf("the server cannot list its queues before v0.8.0"))
	}
	return page, err
}

// Queues walks over the queues in the order of their names.
func (c *Client) Queues(ctx context.Context, q QueueQuery) iter.Seq2[*domain.QueueStats, error] {
	return walk(q.Cursor, func(cursor string) ([]*domain.QueueStats, string, error) {
		at := q
		at.Cursor = cursor
		page, err := c.ListQueues(ctx, at)
		if err != nil {
			return nil, "", err
		}
		return page.Queues, page.NextCursor, nil
	})
}

// QueueStats counts the tasks of one queue and says what keeps workers from getting
// more of them. A queue that nobody has used has zeros.
func (c *Client) QueueStats(ctx context.Context, command string) (*domain.QueueStats, error) {
	return fetch[domain.QueueStats](ctx, c, request(http.MethodGet, queuePath, command))
}

// PauseQueue stops the claims of a queue. Tasks can still be created and finished.
// reason is for people and can be empty. A queue that is paused already keeps the pause
// that it has.
func (c *Client) PauseQueue(ctx context.Context, command, reason string) (*domain.QueuePause, error) {
	return fetch[domain.QueuePause](ctx, c, request(http.MethodPost, queuePath+"/pause", command).with(because{reason}))
}

// ResumeQueue ends a pause. reason is for people and can be empty. The audit trail has it,
// as it has that of the pause.
func (c *Client) ResumeQueue(ctx context.Context, command, reason string) (*domain.QueuePause, error) {
	return fetch[domain.QueuePause](ctx, c, request(http.MethodPost, queuePath+"/resume", command).with(because{reason}))
}

// PurgeQueue deletes tasks of a queue that nobody works on: the ready, the delayed or
// the dead-lettered ones. One call deletes limit of them at most, up to 1000, and 0
// means the default of the server. Repeat it until Remaining is false.
func (c *Client) PurgeQueue(ctx context.Context, command string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	r := request(http.MethodPost, queuePath+"/purge", command).where("state", string(state)).where("limit", number(limit))
	return fetch[domain.QueuePurge](ctx, c, r.bulk())
}

// RequeueDeadLetters does what RequeueTask does for the dead-lettered tasks of a queue.
// One call requeues limit of them at most, up to 1000, and 0 means the default of the
// server. Repeat it until Remaining is false.
func (c *Client) RequeueDeadLetters(ctx context.Context, command string, limit int) (*domain.DLQRequeue, error) {
	r := request(http.MethodPost, queuePath+"/dlq/requeue", command).where("limit", number(limit))
	return fetch[domain.DLQRequeue](ctx, c, r.bulk())
}

// ListTasks returns one page of the tasks of a queue. With Metadata, a page can be
// empty and still have a NextCursor.
func (c *Client) ListTasks(ctx context.Context, command string, q TaskQuery) (*domain.TaskPage, error) {
	r := request(http.MethodGet, queuePath+"/tasks", command).where("state", string(q.State)).page(q.Limit, q.Cursor)
	for key, value := range q.Metadata {
		r.Query.Set(metadataPrefix+key, value)
	}
	return fetch[domain.TaskPage](ctx, c, r)
}

// Tasks walks over the tasks of a queue. A task that changes its state meanwhile can
// be missing.
func (c *Client) Tasks(ctx context.Context, command string, q TaskQuery) iter.Seq2[*domain.Task, error] {
	return walk(q.Cursor, func(cursor string) ([]*domain.Task, string, error) {
		at := q
		at.Cursor = cursor
		page, err := c.ListTasks(ctx, command, at)
		if err != nil {
			return nil, "", err
		}
		return page.Tasks, page.NextCursor, nil
	})
}
