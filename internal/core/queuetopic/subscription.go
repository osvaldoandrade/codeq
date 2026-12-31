package queuetopic

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// commandSeparator stands between the topic and the subscription in the command
// of a subscription's queue. Both names are DNS labels, which cannot contain it,
// so such a command has one reading, and no topic may have its name
// (ValidateIdentity).
const commandSeparator = ":"

const (
	fieldSubscriptionName = "name"
	fieldFilterMetadata   = "filter.metadata"
	fieldAbsoluteExpiry   = "absoluteExpiry"
	fieldVisibilityFloor  = "visibilityFloor"
)

// Subscription is one receiver of a topic (ADR 0025). Each message that is
// published to the topic gives it a task of its own, in the queue Command, and
// Policy governs that queue as the policy of a topic governs the queue of the
// topic (ADR 0020).
type Subscription struct {
	TenantID  string `json:"tenantId"`
	TopicName string `json:"topicName"`
	Name      string `json:"name"`
	// Command is what workers claim: "<topic>:<name>".
	Command domain.Command `json:"command"`
	Policy  Policy         `json:"policy"`
	// Filter chooses the messages the subscription gets. Without one it gets
	// all of them.
	Filter    *Filter   `json:"filter,omitempty"`
	Version   int64     `json:"version"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// SubscriptionPage is one page of the subscriptions of a topic, in the order of
// their names. NextCursor is empty on the last page; otherwise passing it back
// returns the next page.
type SubscriptionPage struct {
	Subscriptions []Subscription `json:"subscriptions"`
	NextCursor    string         `json:"nextCursor,omitempty"`
}

// Filter chooses messages by what their publisher says about them.
type Filter struct {
	// Metadata are the pairs that the metadata of a message must all contain,
	// each with exactly this value.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// NewSubscription validates and normalizes a desired subscription. A filter
// without pairs is no filter.
func NewSubscription(tenantID, topicName, name string, policy Policy, filter *Filter, now time.Time) (Subscription, error) {
	if err := ValidateSubscriptionIdentity(tenantID, topicName, name); err != nil {
		return Subscription{}, err
	}
	if err := refuseAbsoluteExpiry(policy); err != nil {
		return Subscription{}, err
	}
	command := SubscriptionCommand(topicName, name)
	// The policy is that of a queue whose name no topic has, so it may name any
	// topic for its dead letters, also the one the messages come from.
	if err := validatePolicy(string(command), policy); err != nil {
		return Subscription{}, err
	}
	policy.PriorityTiers = slices.Sorted(slices.Values(policy.PriorityTiers))
	filter, err := normalizeFilter(filter)
	if err != nil {
		return Subscription{}, err
	}
	return Subscription{
		TenantID:  tenantID,
		TopicName: topicName,
		Name:      name,
		Command:   command,
		Policy:    policy,
		Filter:    filter,
		CreatedAt: now.UTC(),
		UpdatedAt: now.UTC(),
	}, nil
}

// refuseAbsoluteExpiry keeps absolute expiry out of a subscription. A task with
// an absolute deadline leaves nothing behind when it ends, and the copies of a
// message are how the server knows that the message was published.
func refuseAbsoluteExpiry(policy Policy) error {
	switch {
	case policy.AbsoluteExpiry:
		return &ValidationError{Field: fieldAbsoluteExpiry, Message: "is not available for a subscription"}
	case policy.VisibilityFloor != nil:
		return &ValidationError{Field: fieldVisibilityFloor, Message: "is not available for a subscription"}
	}
	return nil
}

func normalizeFilter(filter *Filter) (*Filter, error) {
	if filter == nil || len(filter.Metadata) == 0 {
		return nil, nil
	}
	// The rule of the messages: a pair that no message can have matches nothing.
	if err := domain.ValidateMetadata(filter.Metadata); err != nil {
		return nil, &ValidationError{Field: fieldFilterMetadata, Message: domain.AsError(err).Message}
	}
	return &Filter{Metadata: maps.Clone(filter.Metadata)}, nil
}

// ValidateSubscriptionIdentity checks the names of a subscription, of its topic
// and of the tenant without requiring a policy.
func ValidateSubscriptionIdentity(tenantID, topicName, name string) error {
	if err := ValidateMessageTopic(tenantID, topicName); err != nil {
		return err
	}
	if !validName(name) {
		return &ValidationError{Field: fieldSubscriptionName, Message: nameRule}
	}
	return nil
}

// SubscriptionCommand is the command of the queue that belongs to a
// subscription.
func SubscriptionCommand(topicName, name string) domain.Command {
	return domain.Command(topicName + commandSeparator + name)
}

// SplitSubscription takes the name of a subscription's queue apart. It reports
// false for a name that no subscription's queue can have.
func SplitSubscription(queue string) (topicName, name string, ok bool) {
	topicName, name, ok = strings.Cut(queue, commandSeparator)
	if !ok || !validName(topicName) || !validName(name) {
		return "", "", false
	}
	return topicName, name, true
}

// SameSubscription reports whether two normalized subscriptions of one name ask
// for the same: the policy and the filter.
func SameSubscription(left, right Subscription) bool {
	return SamePolicy(left.Policy, right.Policy) && maps.Equal(left.Filter.pairs(), right.Filter.pairs())
}

// Accepts reports whether the subscription gets a message with the metadata.
func (s Subscription) Accepts(metadata map[string]string) bool {
	for key, value := range s.Filter.pairs() {
		if got, found := metadata[key]; !found || got != value {
			return false
		}
	}
	return true
}

func (f *Filter) pairs() map[string]string {
	if f == nil {
		return nil
	}
	return f.Metadata
}

// Queue is the subscription as the task path sees it: the topic that has the
// name of its queue. The path asks for the policy of a queue under that name,
// whatever set the policy (ADR 0020).
func (s Subscription) Queue() Topic {
	return Topic{
		TopicID:   PhysicalID(s.TenantID, string(s.Command)),
		TenantID:  s.TenantID,
		TopicName: string(s.Command),
		Policy:    s.Policy,
		Version:   s.Version,
		CreatedAt: s.CreatedAt,
		UpdatedAt: s.UpdatedAt,
	}
}

// CheckSubscribable refuses a subscription of a topic that cannot have any. A
// topic with absolute expiry promises its publishers that a payload does not
// outlive its deadline, and a copy in another queue would.
func (t Topic) CheckSubscribable() error {
	if t.Policy.AbsoluteExpiry {
		return &ValidationError{Field: fieldTopicName, Message: "names a topic with absoluteExpiry, which cannot have subscriptions"}
	}
	return nil
}
