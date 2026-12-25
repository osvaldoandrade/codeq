package queuetopic

import (
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/task"
)

// This file holds what a policy does to the tasks of its queue, and the rules
// for a cluster that does not enforce policies yet. Releases before v0.7.0
// store every field of a topic and apply the ones of absolute expiry only.

// highestStoredTier is the highest priority those releases accepted as a tier.
const highestStoredTier = 10

// NewUnenforced is New by the rules of the releases before v0.7.0, for a
// cluster that may still have members of one: a topic must be one that they
// accept and understand. pending says what the cluster is waiting for.
func NewUnenforced(tenantID, topicName string, policy Policy, now time.Time, pending error) (Topic, error) {
	return newTopic(tenantID, topicName, policy, now, func(topicName string, policy Policy) error {
		if policy.Retry != nil || policy.DLQRetentionSeconds != 0 {
			return &UnavailableError{Reason: "'retry' and 'dlqRetentionSeconds' cannot be set yet: " + pending.Error()}
		}
		if err := validatePriorities(policy.PriorityTiers, highestStoredTier); err != nil {
			return err
		}
		if err := validateAttempts(policy); err != nil {
			return err
		}
		if err := validateDeadLetterName(topicName, policy.DeadLetterTopicRef); err != nil {
			return err
		}
		if err := validateLimits(policy); err != nil {
			return err
		}
		return policy.validateDispatch(len(policy.PriorityTiers))
	})
}

// Unenforced returns the part of a stored policy that applies while the cluster
// does not enforce policies: the rules of absolute expiry, as in the releases
// before v0.7.0, and the dispatch limits, which are switched on by themselves.
func (p Policy) Unenforced() Policy {
	applies := Policy{MaxConsumers: p.MaxConsumers, Dispatch: p.Dispatch}
	if p.AbsoluteExpiry {
		applies.AbsoluteExpiry, applies.RetentionSeconds, applies.VisibilityFloor = true, p.RetentionSeconds, p.VisibilityFloor
	}
	return applies
}

// AllowsPriority reports whether a task of the queue may have the priority. A
// policy without tiers allows any. A stored tier of 10 stands for 9 as well: a
// task that asked for 10 always got 9, the highest there is.
func (p Policy) AllowsPriority(priority int) bool {
	return len(p.PriorityTiers) == 0 || slices.ContainsFunc(p.PriorityTiers, func(tier int) bool {
		return priority == tier || priority == task.NormalizePriority(tier)
	})
}

// LowestPriority is the priority of a task that the server itself adds to the
// queue: 0, or the lowest tier where 0 is not allowed.
func (p Policy) LowestPriority() int {
	if p.AllowsPriority(task.MinPriority) {
		return task.MinPriority
	}
	return task.NormalizePriority(slices.Min(p.PriorityTiers))
}

// CheckDeadLetterTopic returns a ValidationError when the topic ref would send
// the dead letters of the topic name back to it, itself or by way of others.
// topic looks up a policy of the same tenant. The way ends at a topic that does
// not exist, so topics can be created in any order: the one that closes a circle
// is refused. It also ends at one with absolute expiry, whose dead letters stay
// where they are.
func CheckDeadLetterTopic(name, ref string, topic func(name string) (Policy, bool, error)) error {
	var way []string
	for next := ref; next != "" && !slices.Contains(way, next); {
		way = append(way, next)
		if next == name {
			return &ValidationError{Field: fieldDeadLetter, Message: "leads back to this topic: " + strings.Join(way, ", ")}
		}
		policy, exists, err := topic(next)
		if err != nil {
			return err
		}
		if !exists || policy.AbsoluteExpiry {
			return nil
		}
		next = policy.DeadLetterTopicRef
	}
	return nil
}
