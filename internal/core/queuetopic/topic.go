// Package queuetopic owns the tenant-scoped queue topic policy.
package queuetopic

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	maxAttempts        = 100
	maxConsumers       = 10000
	maxPriorityTiers   = 10
	maxRetentionSecond = 2147483647
	// maxRetrySeconds is 30 days, the longest delay a client may ask for
	// (limits.maxDelaySeconds).
	maxRetrySeconds = 30 * 24 * 60 * 60

	fieldDeadLetter    = "deadLetterTopicRef"
	fieldDLQRetention  = "dlqRetentionSeconds"
	fieldMaxAttempts   = "maxAttempts"
	fieldMaxConsumers  = "maxConsumers"
	fieldPriorityTiers = "priorityTiers"
	fieldRetention     = "retentionSeconds"
	fieldRetryBase     = "retry.baseSeconds"
	fieldRetryMax      = "retry.maxSeconds"
	fieldRetryPolicy   = "retry.policy"
	fieldTenantID      = "tenantId"
	fieldTopicName     = "topicName"
)

// How long a finished task and its result are kept in a queue whose topic does
// not say, counted from the moment it finished: 24 hours, and 14 days when it
// failed, so that somebody who comes back from a holiday still finds it.
const (
	DefaultRetentionSeconds    = 24 * 60 * 60
	DefaultDLQRetentionSeconds = 14 * 24 * 60 * 60
)

// The ways in which the delay of a retry grows with the attempts of a task.
// internal/backoff knows them, and the server setting backoffPolicy has the same
// values.
const (
	retryFixed       = "fixed"
	retryLinear      = "linear"
	retryExponential = "exponential"
	retryFullJitter  = "exp_full_jitter"
	retryEqualJitter = "exp_equal_jitter"
)

var retryPolicies = []string{retryFixed, retryLinear, retryExponential, retryFullJitter, retryEqualJitter}

var (
	tenantPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)
	namePattern   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

// Policy is the provider contract stored for a QueueTopic. It governs the queue
// with the name of the topic (ADR 0020).
type Policy struct {
	// PriorityTiers are the priorities a task of the queue may have.
	PriorityTiers []int `json:"priorityTiers"`
	// MaxAttempts is how often a task is delivered that does not say itself.
	MaxAttempts int `json:"maxAttempts"`
	// Retry is the backoff of the queue. Without it the one of the server
	// applies.
	Retry *Retry `json:"retry,omitempty"`
	// DeadLetterTopicRef names the topic whose queue gets a new task for each
	// task of this queue that is dead-lettered, while that topic exists. It has
	// no effect on a topic with AbsoluteExpiry, whose payloads must not outlive
	// their deadline.
	DeadLetterTopicRef string `json:"deadLetterTopicRef"`
	// RetentionSeconds is how long a finished task and its result are kept.
	// For a topic with AbsoluteExpiry it bounds the deadline of a task instead.
	RetentionSeconds int `json:"retentionSeconds,omitempty"`
	// DLQRetentionSeconds is the same for a dead-lettered task.
	DLQRetentionSeconds int `json:"dlqRetentionSeconds,omitempty"`
	// MaxConsumers is how many tasks of the queue may be in progress at once
	// (ADR 0021).
	MaxConsumers    int        `json:"maxConsumers,omitempty"`
	AbsoluteExpiry  bool       `json:"absoluteExpiry,omitempty"`
	VisibilityFloor *time.Time `json:"visibilityFloor,omitempty"`
	Dispatch
}

// Retry says how long a task waits for its next delivery when its lease ran
// out, or when a nack leaves the delay to the server.
type Retry struct {
	Policy      string `json:"policy"`
	BaseSeconds int    `json:"baseSeconds"`
	MaxSeconds  int    `json:"maxSeconds"`
}

// WithDefaults returns the policy a queue works under: what p sets, and for
// the rest the settings of the server, which defaults holds. The zero Policy
// is the one of a queue without a topic. What neither of them sets restricts
// nothing: every priority, any number of consumers, no dead-letter topic.
func (p Policy) WithDefaults(defaults Policy) Policy {
	if p.MaxAttempts == 0 {
		p.MaxAttempts = defaults.MaxAttempts
	}
	if p.RetentionSeconds == 0 {
		p.RetentionSeconds = defaults.RetentionSeconds
	}
	if p.DLQRetentionSeconds == 0 {
		p.DLQRetentionSeconds = defaults.DLQRetentionSeconds
	}
	return p
}

// Topic is a persisted, tenant-scoped QueueTopic realization.
type Topic struct {
	TopicID   string    `json:"topicId"`
	TenantID  string    `json:"tenantId"`
	TopicName string    `json:"topicName"`
	Policy    Policy    `json:"policy"`
	Version   int64     `json:"version"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Page is one page of the topics of a tenant, in the order of their names.
// NextCursor is empty on the last page; otherwise passing it back returns the next
// page.
type Page struct {
	Topics     []Topic `json:"topics"`
	NextCursor string  `json:"nextCursor,omitempty"`
}

// New validates and normalizes a desired topic. Whether its dead-letter topic
// can be used depends on the other topics; see CheckDeadLetterTopic.
func New(tenantID, topicName string, policy Policy, now time.Time) (Topic, error) {
	if err := ValidateIdentity(tenantID, topicName); err != nil {
		return Topic{}, err
	}
	if err := validatePolicy(topicName, policy); err != nil {
		return Topic{}, err
	}
	if policy.VisibilityFloor != nil && (policy.VisibilityFloor.IsZero() || policy.VisibilityFloor.After(now)) {
		return Topic{}, &ValidationError{Field: "visibilityFloor", Message: "must be a nonzero timestamp no later than now"}
	}

	normalized := policy
	normalized.PriorityTiers = slices.Clone(policy.PriorityTiers)
	if policy.VisibilityFloor != nil {
		value := policy.VisibilityFloor.UTC()
		normalized.VisibilityFloor = &value
	}
	slices.Sort(normalized.PriorityTiers)

	return Topic{
		TopicID:   PhysicalID(tenantID, topicName),
		TenantID:  tenantID,
		TopicName: topicName,
		Policy:    normalized,
		CreatedAt: now.UTC(),
		UpdatedAt: now.UTC(),
	}, nil
}

// PhysicalID returns the provider identifier. Tenant ownership is never read
// from the request body; it is supplied by the authenticated request context.
func PhysicalID(tenantID, topicName string) string {
	return tenantID + "." + topicName
}

// SamePolicy reports semantic equality after New has normalized the priorities.
func SamePolicy(left, right Policy) bool {
	return left.MaxAttempts == right.MaxAttempts &&
		sameRetry(left.Retry, right.Retry) &&
		left.DeadLetterTopicRef == right.DeadLetterTopicRef &&
		left.RetentionSeconds == right.RetentionSeconds &&
		left.DLQRetentionSeconds == right.DLQRetentionSeconds &&
		left.MaxConsumers == right.MaxConsumers &&
		left.AbsoluteExpiry == right.AbsoluteExpiry && sameFloor(left.VisibilityFloor, right.VisibilityFloor) &&
		left.Dispatch == right.Dispatch &&
		slices.Equal(left.PriorityTiers, right.PriorityTiers)
}

func sameRetry(left, right *Retry) bool {
	return left == right || left != nil && right != nil && *left == *right
}

func sameFloor(left, right *time.Time) bool {
	return left == nil && right == nil || left != nil && right != nil && left.Equal(*right)
}

// ValidateTenant checks a tenant identifier.
func ValidateTenant(tenantID string) error {
	if !tenantPattern.MatchString(tenantID) {
		return &ValidationError{Field: fieldTenantID, Message: "must match ^[a-z][a-z0-9-]{1,62}$"}
	}
	return nil
}

// ValidateIdentity checks the tenant and the name of a topic without requiring
// a policy.
//
// A topic is the policy of the queue with its name, and a queue has the name of
// its command in lower case, so a topic may have any such name. Two kinds of
// names are no topic's: the one of a subscription's queue, which has its policy
// from the subscription, and one that starts with the tenant and a dot, because
// a command that starts so has the topic that the rest names (see
// ValidateMessageTopic for the topics that take messages).
func ValidateIdentity(tenantID, topicName string) error {
	if err := ValidateTenant(tenantID); err != nil {
		return err
	}
	switch _, _, ofSubscription := SplitSubscription(topicName); {
	case validName(topicName):
		return nil
	case len(topicName) > maxNameLength || topicName != strings.ToLower(topicName) || !domain.ValidCommand(domain.Command(topicName)):
		return &ValidationError{Field: fieldTopicName, Message: queueRule}
	case ofSubscription:
		return &ValidationError{Field: fieldTopicName, Message: "is the name of a subscription's queue, which has its policy from the subscription"}
	case strings.HasPrefix(topicName, tenantID+"."):
		return &ValidationError{Field: fieldTopicName, Message: "starts with the tenant and a dot: a command that starts so has the topic that the rest names"}
	}
	return nil
}

// ValidateMessageTopic checks the tenant and the name of a topic that messages
// are published to and that has subscriptions. Its name is a DNS label. No other
// name can stand in front of the ':' in the command of a subscription's queue, so
// a topic with another name is the policy of a queue and nothing else.
func ValidateMessageTopic(tenantID, topicName string) error {
	if err := ValidateTenant(tenantID); err != nil {
		return err
	}
	if !validName(topicName) {
		return &ValidationError{Field: fieldTopicName, Message: nameRule + messageTopicRule}
	}
	return nil
}

const (
	// nameRule describes the names of subscriptions, and of the topics that
	// take messages and dead letters.
	nameRule = "must be a DNS label with at most 63 characters"
	// messageTopicRule goes on where the name of a topic has to be such a label.
	messageTopicRule = ": a topic with another name is the policy of a queue only, without messages and subscriptions"
	// queueRule describes the names of topics.
	queueRule = "must be the name of a command in lower case: 1 to 136 characters from [a-z0-9._:@+-], starting with a letter or a digit"
	// maxNameLength is the longest name of a topic. With the longest tenant and
	// the dot in front it is a command of 200 characters, the longest there is:
	// the tasks of a topic can be created under its PhysicalID.
	maxNameLength = 136
)

func validName(name string) bool { return len(name) <= 63 && namePattern.MatchString(name) }

// TakesMessages reports whether a topic of the name can be published to and can
// have subscriptions (ValidateMessageTopic).
func TakesMessages(topicName string) bool { return validName(topicName) }

func validatePolicy(topicName string, policy Policy) error {
	if err := validatePriorities(policy.PriorityTiers); err != nil {
		return err
	}
	if err := validateAttempts(policy); err != nil {
		return err
	}
	if policy.DeadLetterTopicRef != "" {
		if err := validateDeadLetterName(topicName, policy.DeadLetterTopicRef); err != nil {
			return err
		}
	}
	if err := validateRetry(policy.Retry); err != nil {
		return err
	}
	if err := validateLimits(policy); err != nil {
		return err
	}
	return policy.validateDispatch(len(policy.PriorityTiers))
}

func validatePriorities(priorities []int) error {
	if len(priorities) == 0 || len(priorities) > maxPriorityTiers {
		return &ValidationError{Field: fieldPriorityTiers, Message: "must contain between 1 and 10 priorities"}
	}
	seen := make(map[int]struct{}, len(priorities))
	for _, priority := range priorities {
		if priority < task.MinPriority || priority > task.MaxPriority {
			return &ValidationError{Field: fieldPriorityTiers, Message: fmt.Sprintf("priorities must be integers from %d through %d", task.MinPriority, task.MaxPriority)}
		}
		if _, exists := seen[priority]; exists {
			return &ValidationError{Field: fieldPriorityTiers, Message: "priorities must be unique"}
		}
		seen[priority] = struct{}{}
	}
	return nil
}

func validateAttempts(policy Policy) error {
	if policy.MaxAttempts < 1 || policy.MaxAttempts > maxAttempts {
		return &ValidationError{Field: fieldMaxAttempts, Message: "must be between 1 and 100"}
	}
	return nil
}

func validateDeadLetterName(topicName, ref string) error {
	if !validName(ref) {
		return &ValidationError{Field: fieldDeadLetter, Message: nameRule}
	}
	if ref == topicName {
		return &ValidationError{Field: fieldDeadLetter, Message: "must differ from topicName"}
	}
	return nil
}

func validateRetry(retry *Retry) error {
	switch {
	case retry == nil:
		return nil
	case !slices.Contains(retryPolicies, retry.Policy):
		return &ValidationError{Field: fieldRetryPolicy, Message: "must be one of " + strings.Join(retryPolicies, ", ")}
	case retry.MaxSeconds < 1 || retry.MaxSeconds > maxRetrySeconds:
		return &ValidationError{Field: fieldRetryMax, Message: fmt.Sprintf("must be between 1 and %d", maxRetrySeconds)}
	case retry.BaseSeconds < 1 || retry.BaseSeconds > retry.MaxSeconds:
		return &ValidationError{Field: fieldRetryBase, Message: "must be between 1 and " + fieldRetryMax}
	}
	return nil
}

func validateLimits(policy Policy) error {
	if policy.AbsoluteExpiry && policy.RetentionSeconds <= 0 {
		return &ValidationError{Field: fieldRetention, Message: "must be positive for absolute expiry"}
	}
	if !policy.AbsoluteExpiry && policy.VisibilityFloor != nil {
		return &ValidationError{Field: "visibilityFloor", Message: "requires absoluteExpiry"}
	}
	if policy.RetentionSeconds < 0 || policy.RetentionSeconds > maxRetentionSecond {
		return &ValidationError{Field: fieldRetention, Message: "must be between 0 and 2147483647"}
	}
	if policy.AbsoluteExpiry && policy.DLQRetentionSeconds != 0 {
		return &ValidationError{Field: fieldDLQRetention, Message: "does not apply with absoluteExpiry, where a task is kept until its deadline"}
	}
	if policy.DLQRetentionSeconds < 0 || policy.DLQRetentionSeconds > maxRetentionSecond {
		return &ValidationError{Field: fieldDLQRetention, Message: "must be between 0 and 2147483647"}
	}
	if policy.MaxConsumers < 0 || policy.MaxConsumers > maxConsumers {
		return &ValidationError{Field: fieldMaxConsumers, Message: "must be between 0 and 10000"}
	}
	return nil
}
