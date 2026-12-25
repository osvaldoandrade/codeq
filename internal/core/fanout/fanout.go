// Package fanout holds the rules by which a message that is published to a topic
// becomes tasks (ADR 0025): who gets it, what each copy looks like, and what a
// publisher that repeats itself has already written.
package fanout

import (
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// maxIDLength is the longest ID of a message. The ID of a copy is a task ID,
// which has up to 200 characters, and the name of a subscription takes up to 63
// of them and the separator one.
const maxIDLength = 200 - 63 - 1

var (
	// ErrInvalidID rejects the ID a publisher chose for its message.
	ErrInvalidID = domain.ErrInvalidRequest.Withf("invalid 'messageId' (it has 1-%d characters from [A-Za-z0-9._:@+-], starting with a letter or digit)", maxIDLength)
	// ErrKeyOnShards rejects a message with a concurrency key on a store with
	// several shards. All tasks of a key live on one shard (ADR 0021), and a copy
	// on the one that owns its ID. No choice of the message ID makes the two the
	// same for every copy: with 2, 4 or 8 shards the place of one copy decides the
	// places of all others.
	ErrKeyOnShards = domain.ErrInvalidRequest.Withf("a message cannot have a 'concurrencyKey' on a server with more than one shard")
)

// ValidID reports whether a publisher may give a message this ID.
func ValidID(id string) bool { return len(id) <= maxIDLength && domain.ValidTaskID(id) }

// Message is what a publisher gives to a topic.
type Message struct {
	ID string
	// Named says that the publisher chose the ID. It may have published the
	// message before.
	Named bool
	// TenantID and Topic name the topic.
	TenantID string
	Topic    string
	Payload  string
	Priority int
	Webhook  string
	Metadata map[string]string
	// MaxAttempts and MaxDeferrals bound the deliveries of each copy. Zero
	// leaves them to the policy of its subscription and to the server.
	MaxAttempts  int
	MaxDeferrals int
	TraceParent  string
	TraceState   string
	// ConcurrencyKey is that of every copy, and ConcurrencyLimit its limit (ADR
	// 0021). A key belongs to one queue, so the copies of a subscription share it
	// with each other and not with those of another one.
	ConcurrencyKey   string
	ConcurrencyLimit int
	// VisibleAt is when the copies become claimable. The zero time means at
	// once.
	VisibleAt time.Time
}

// CopyID is the ID of the task that a message becomes for a subscription. The
// name of a subscription has no colon in it, so two messages never share one.
func CopyID(messageID, subscription string) string { return messageID + ":" + subscription }

// Recipients are the names of the subscriptions that get a message, in groups:
// the copies of one group are stored together or not at all, and the groups one
// after the other, in this order. Every copy records them, so any copy that is
// left tells who the message was for and how far the publisher has come.
type Recipients [][]string

// Written returns how many of the groups were stored when has knows the copies
// that are there. A copy goes away some time after it was finished, so one that
// is not there may still have been stored: with the others of its group, or
// before a group that came later.
func (r Recipients) Written(has func(subscription string) bool) int {
	for n := len(r); n > 0; n-- {
		if slices.ContainsFunc(r[n-1], has) {
			return n
		}
	}
	return 0
}

// Accepting returns the names of the subscriptions that get the message, in the
// order of subs.
func (m Message) Accepting(subs []queuetopic.Subscription) []string {
	var names []string
	for _, sub := range subs {
		if sub.Accepts(m.Metadata) {
			names = append(names, sub.Name)
		}
	}
	return names
}

// Copy returns the task that the message becomes for a subscription, as it is
// when it is created at the given time.
//
// The policy of the subscription says how the copy is treated, and it has the
// attempts unless the message sets them.
func (m Message) Copy(sub queuetopic.Subscription, recipients Recipients, now time.Time) *domain.Task {
	return &domain.Task{
		ID:                CopyID(m.ID, sub.Name),
		Command:           sub.Command,
		Payload:           m.Payload,
		Priority:          m.priorityIn(sub.Policy),
		Webhook:           m.Webhook,
		Metadata:          m.Metadata,
		TraceParent:       m.TraceParent,
		TraceState:        m.TraceState,
		MaxAttempts:       cmp.Or(m.MaxAttempts, sub.Policy.MaxAttempts),
		MaxDeferrals:      m.MaxDeferrals,
		ConcurrencyKey:    m.ConcurrencyKey,
		ConcurrencyLimit:  m.ConcurrencyLimit,
		Status:            domain.StatusPending,
		LastKnownLocation: task.EnqueueLocation(m.Delayed(now)),
		TenantID:          m.TenantID,
		CreatedAt:         now,
		UpdatedAt:         now,
		MessageID:         m.ID,
		Subscription:      sub.Name,
		Recipients:        recipients,
	}
}

// priorityIn returns the priority of the copy for a subscription with this policy.
// It is that of the message, whatever tiers the policy has: the topic decides which
// priorities a publisher may ask for, once for all copies. An ordered queue is the
// exception. It has a single priority, and a copy with a higher one would pass the
// earlier messages of its key.
func (m Message) priorityIn(policy queuetopic.Policy) int {
	if policy.Ordered {
		return policy.PriorityTiers[0]
	}
	return task.NormalizePriority(m.Priority)
}

// Delayed reports whether the copies wait before a worker can claim them, when
// they are created at the given time.
func (m Message) Delayed(now time.Time) bool { return m.VisibleAt.After(now) }

// IsCopy reports whether t, a task that has the ID of the copy for a
// subscription, is that copy. It fails when t is a copy of another message with
// the same ID: with another payload or other metadata.
func (m Message) IsCopy(t *domain.Task, subscription string) (bool, error) {
	if t.TenantID != m.TenantID || t.MessageID != m.ID || t.Subscription != subscription ||
		t.Command != queuetopic.SubscriptionCommand(m.Topic, subscription) {
		return false, nil
	}
	if !maps.Equal(t.Metadata, m.Metadata) || !samePayload(t.Payload, m.Payload) {
		return false, domain.ErrTaskIDConflict.Withf("the message ID names a message with another payload or other metadata")
	}
	return true, nil
}

// samePayload reports whether two payloads are the same JSON value, with every
// number written the same way. HTTP and the stream write one value in two ways, and
// a publisher may repeat on the other.
func samePayload(left, right string) bool {
	if left == right {
		return true
	}
	a, b := canonical(left), canonical(right)
	return a != "" && a == b
}

// canonical writes a JSON value the way the HTTP API stores it, or returns ""
// when payload is none. A float64 would take two whole numbers above 2^53 for one.
func canonical(payload string) string {
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil || decoder.Decode(new(any)) != io.EOF {
		return ""
	}
	text, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(text)
}

// Copy names one task of a message.
type Copy struct {
	Subscription string `json:"subscription"`
	ID           string `json:"id"`
}

// Published says what became of a message. Its JSON form is the answer to the
// publisher.
type Published struct {
	MessageID string `json:"messageId"`
	// Tasks are the copies of the message, by the names of the subscriptions. A
	// repeat names the same ones as the first publish, also those that were
	// finished and removed since.
	Tasks []Copy `json:"tasks"`
	// Repeated says that the message had been published before, at least to some
	// of its recipients.
	Repeated bool `json:"-"`
	// Stored counts the copies that this publish has written.
	Stored int `json:"-"`
}

// Add notes that the message has the copies of these subscriptions.
func (p *Published) Add(subscriptions ...string) {
	for _, name := range subscriptions {
		p.Tasks = append(p.Tasks, Copy{Subscription: name, ID: CopyID(p.MessageID, name)})
	}
	slices.SortFunc(p.Tasks, func(a, b Copy) int { return strings.Compare(a.Subscription, b.Subscription) })
}
