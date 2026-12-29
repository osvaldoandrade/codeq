package adminclient

import (
	"context"
	"iter"
	"net/http"
	"time"
)

const (
	topicsPath = "/v1/codeq/admin/topics"
	topicPath  = topicsPath + "/{topicName}"
)

// Topic says how the server treats the queue with its name. That name is the command of
// the tasks in lower case. So only a command of at most 63 letters, digits and dashes can
// have a topic: send-invoice can, and send_invoice cannot.
type Topic struct {
	ID       string      `json:"topicId"`
	TenantID string      `json:"tenantId"`
	Name     string      `json:"topicName"`
	Policy   TopicPolicy `json:"policy"`
	// Version begins at 1 and goes up with every change of the policy.
	Version   int64     `json:"version"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// TopicPolicy is the policy of a queue. PriorityTiers and MaxAttempts are required.
type TopicPolicy struct {
	// PriorityTiers are the priorities a task of the queue may have, from 0 to 9.
	PriorityTiers []int `json:"priorityTiers"`
	// MaxAttempts is how often a task is delivered that does not say itself, from 1
	// to 100.
	MaxAttempts int `json:"maxAttempts"`
	// Retry is the backoff of the queue. Without it the one of the server applies.
	Retry *RetryPolicy `json:"retry,omitempty"`
	// DeadLetterTopicRef names the topic whose queue gets a new task for each task of
	// this queue that is dead-lettered.
	DeadLetterTopicRef string `json:"deadLetterTopicRef"`
	// RetentionSeconds is how long a finished task and its result are kept, and
	// DLQRetentionSeconds the same for a dead-lettered one. 0 means the default of
	// the server. With AbsoluteExpiry the first one bounds the deadline of a task.
	RetentionSeconds    int `json:"retentionSeconds,omitempty"`
	DLQRetentionSeconds int `json:"dlqRetentionSeconds,omitempty"`
	// MaxConsumers is how many tasks of the queue may be in progress at once. 0 is no
	// limit.
	MaxConsumers int `json:"maxConsumers,omitempty"`
	// MaxDispatchPerSecond is how many tasks are delivered per second in the long
	// run, and 0 is no limit. DispatchBurst is how many are delivered at once after a
	// quiet time.
	MaxDispatchPerSecond float64 `json:"maxDispatchPerSecond,omitempty"`
	DispatchBurst        int     `json:"dispatchBurst,omitempty"`
	// MaxInFlightPerKey is how many tasks with the same concurrency key may be in
	// progress at once, for a task that brings no limit of its own. 0 means 1.
	MaxInFlightPerKey int `json:"maxInFlightPerKey,omitempty"`
	// Ordered delivers the tasks of a concurrency key one at a time and in the order
	// of their creation.
	Ordered bool `json:"ordered,omitempty"`
	// AbsoluteExpiry removes every task at its deadline, and VisibilityFloor hides
	// the ones created before a time. See docs/absolute-expiry.md of the server.
	AbsoluteExpiry  bool       `json:"absoluteExpiry,omitempty"`
	VisibilityFloor *time.Time `json:"visibilityFloor,omitempty"`
}

// RetryPolicy says how long a task waits for its next delivery when its lease ran out
// or a worker left the delay to the server.
type RetryPolicy struct {
	// Policy is fixed, linear, exponential, exp_full_jitter or exp_equal_jitter.
	Policy      string `json:"policy"`
	BaseSeconds int    `json:"baseSeconds"`
	MaxSeconds  int    `json:"maxSeconds"`
}

// TopicQuery selects a page of the topics.
type TopicQuery struct {
	Limit  int
	Cursor string
}

// TopicPage is one page of topics. NextCursor is empty on the last one.
type TopicPage struct {
	Topics     []*Topic `json:"topics"`
	NextCursor string   `json:"nextCursor,omitempty"`
}

// PutTopic creates a topic or replaces its policy, all of it: a field that policy
// leaves out goes back to its default.
func (c *Client) PutTopic(ctx context.Context, name string, policy TopicPolicy) (*Topic, error) {
	return fetch[Topic](ctx, c, request(http.MethodPut, topicPath, name).with(policy))
}

// GetTopic returns a topic, or domain.ErrNotFound.
func (c *Client) GetTopic(ctx context.Context, name string) (*Topic, error) {
	return fetch[Topic](ctx, c, request(http.MethodGet, topicPath, name))
}

// DeleteTopic removes a topic. Its queue goes on under the defaults of the server. A
// topic that does not exist is no error, and one that is in use is refused with
// domain.ErrTopicInUse.
func (c *Client) DeleteTopic(ctx context.Context, name string) error {
	return c.do(ctx, request(http.MethodDelete, topicPath, name).where("deletionPolicy", "Delete"), nil)
}

// ListTopics returns one page of the topics, in the order of their names.
func (c *Client) ListTopics(ctx context.Context, q TopicQuery) (*TopicPage, error) {
	return fetch[TopicPage](ctx, c, request(http.MethodGet, topicsPath).page(q.Limit, q.Cursor))
}

// Topics walks over all topics, in the order of their names.
func (c *Client) Topics(ctx context.Context, q TopicQuery) iter.Seq2[*Topic, error] {
	return walk(q.Cursor, func(cursor string) ([]*Topic, string, error) {
		at := q
		at.Cursor = cursor
		page, err := c.ListTopics(ctx, at)
		if err != nil {
			return nil, "", err
		}
		return page.Topics, page.NextCursor, nil
	})
}
