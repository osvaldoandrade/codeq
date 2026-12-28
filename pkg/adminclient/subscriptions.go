package adminclient

import (
	"context"
	"net/http"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	subscriptionsPath = topicPath + "/subscriptions"
	subscriptionPath  = subscriptionsPath + "/{name}"
	// inUse is the code of domain.ErrSubscriptionInUse.
	inUse = "subscription_in_use"
)

// SubscriptionSpec is the policy of the queue of a subscription, and which messages
// get there.
type SubscriptionSpec struct {
	TopicPolicy
	// Filter chooses the messages. Without one the subscription gets all of them.
	Filter *SubscriptionFilter `json:"filter,omitempty"`
}

// SubscriptionFilter chooses messages by what their publisher says about them.
type SubscriptionFilter struct {
	// Metadata are the pairs that the metadata of a message must all contain, each
	// with exactly this value.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Subscription is one receiver of a topic. Every message that its filter accepts
// becomes a task in its own queue.
type Subscription struct {
	TenantID string `json:"tenantId"`
	Topic    string `json:"topicName"`
	Name     string `json:"name"`
	// Command is what workers claim: "<topic>:<name>".
	Command string              `json:"command"`
	Policy  TopicPolicy         `json:"policy"`
	Filter  *SubscriptionFilter `json:"filter,omitempty"`
	// Version begins at 1 and goes up with every change of the policy or the filter.
	Version   int64     `json:"version"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// PutSubscription creates a subscription of a topic or replaces its policy and its
// filter.
func (c *Client) PutSubscription(ctx context.Context, topic, name string, spec SubscriptionSpec) (*Subscription, error) {
	return fetch[Subscription](ctx, c, request(http.MethodPut, subscriptionPath, topic, name).with(spec))
}

// GetSubscription returns a subscription, or domain.ErrNotFound.
func (c *Client) GetSubscription(ctx context.Context, topic, name string) (*Subscription, error) {
	return fetch[Subscription](ctx, c, request(http.MethodGet, subscriptionPath, topic, name))
}

// ListSubscriptions returns every subscription of a topic, in the order of their names.
func (c *Client) ListSubscriptions(ctx context.Context, topic string) ([]*Subscription, error) {
	var all struct {
		Subscriptions []*Subscription `json:"subscriptions"`
	}
	err := c.do(ctx, request(http.MethodGet, subscriptionsPath, topic), &all)
	return all.Subscriptions, err
}

// DeleteSubscription removes a subscription that has no tasks. While tasks wait in
// its queue it is refused with domain.ErrSubscriptionInUse. A subscription that does
// not exist is no error.
func (c *Client) DeleteSubscription(ctx context.Context, topic, name string) error {
	return c.do(ctx, deletion(topic, name), nil)
}

// PurgeSubscription removes a subscription and every task that waits in its queue. The
// server deletes the tasks step by step, and the call goes on until none is left or the
// context ends. It needs the scope codeq:queues:manage too.
func (c *Client) PurgeSubscription(ctx context.Context, topic, name string) error {
	r := deletion(topic, name).where("purge", "true")
	r.waits = func(refusal error) bool { return domain.CodeOf(refusal) == inUse }
	return c.do(ctx, r, nil)
}

func deletion(topic, name string) call {
	return request(http.MethodDelete, subscriptionPath, topic, name).where("deletionPolicy", "Delete")
}
