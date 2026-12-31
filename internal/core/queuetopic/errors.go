package queuetopic

import (
	"fmt"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Every error of this package unwraps to the domain.Error a client gets for
// it: its code, with the text of the error as the message.

// ValidationError reports a field-level contract violation.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("invalid %s: %s", e.Field, e.Message)
}

// Unwrap gives the error the code domain.ErrValidationFailed.
func (e *ValidationError) Unwrap() error { return domain.ErrValidationFailed.Withf("%s", e.Error()) }

// InvalidField names the refused field in the answer.
func (e *ValidationError) InvalidField() string { return e.Field }

// NotFoundError reports that a tenant-scoped topic does not exist. With
// QueueOnly there is one, but only as the policy of a queue: for whoever wants to
// publish to it there is no such topic.
type NotFoundError struct {
	TopicID   string
	QueueOnly bool
}

func (e *NotFoundError) Error() string {
	if e.QueueOnly {
		return fmt.Sprintf("queue topic %q takes no messages: its name is no DNS label, so it is the policy of a queue only", e.TopicID)
	}
	return fmt.Sprintf("queue topic %q not found", e.TopicID)
}

// Unwrap gives the error the code domain.ErrNotFound.
func (e *NotFoundError) Unwrap() error { return domain.ErrNotFound.Withf("%s", e.Error()) }

// ConflictError refuses to delete a topic, or to end its absoluteExpiry
// policy, while tasks with an absolute deadline, or the records that refuse
// their replay, still depend on that policy.
type ConflictError struct {
	TopicID string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("queue topic %q still holds tasks with an absolute deadline, or their replay records", e.TopicID)
}

// Unwrap gives the error the code domain.ErrTopicInUse.
func (e *ConflictError) Unwrap() error { return domain.ErrTopicInUse.Withf("%s", e.Error()) }

// SubscribedError refuses to delete a topic, or to give it absolute expiry,
// while it has subscriptions.
type SubscribedError struct {
	TopicID string
}

func (e *SubscribedError) Error() string {
	return fmt.Sprintf("queue topic %q still has subscriptions; delete them first", e.TopicID)
}

// Unwrap gives the error the code domain.ErrTopicInUse.
func (e *SubscribedError) Unwrap() error { return domain.ErrTopicInUse.Withf("%s", e.Error()) }

// SubscriptionNotFoundError reports that a topic has no subscription of a name.
type SubscriptionNotFoundError struct {
	TopicID string
	Name    string
}

func (e *SubscriptionNotFoundError) Error() string {
	return fmt.Sprintf("queue topic %q has no subscription %q", e.TopicID, e.Name)
}

// Unwrap gives the error the code domain.ErrNotFound.
func (e *SubscriptionNotFoundError) Unwrap() error { return domain.ErrNotFound.Withf("%s", e.Error()) }

// SubscriptionInUseError refuses to delete a subscription while tasks wait in
// its queue. Purging says that the request deletes them, and that it could not
// delete them all in the time it has.
type SubscriptionInUseError struct {
	TopicID string
	Name    string
	Purging bool
}

func (e *SubscriptionInUseError) Error() string {
	remedy := "'purge=true' deletes them"
	if e.Purging {
		remedy = "a part of them is deleted; send the request again to go on"
	}
	return fmt.Sprintf("tasks still wait in the subscription %q of queue topic %q; %s", e.Name, e.TopicID, remedy)
}

// Unwrap gives the error the code domain.ErrSubscriptionInUse.
func (e *SubscriptionInUseError) Unwrap() error {
	return domain.ErrSubscriptionInUse.Withf("%s", e.Error())
}

// UnavailableError reports a storage mode that cannot safely persist topics.
type UnavailableError struct {
	Reason string
}

func (e *UnavailableError) Error() string {
	return "queue topic administration unavailable: " + e.Reason
}

// Unwrap gives the error the code domain.ErrFeatureUnavailable.
func (e *UnavailableError) Unwrap() error { return domain.ErrFeatureUnavailable.Withf("%s", e.Error()) }
