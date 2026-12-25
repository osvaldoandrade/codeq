package pebble

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"
	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the routing of dead letters (ADR 0020). A topic can name a
// dead-letter topic. While that topic exists, its queue gets a new task for
// every task that is dead-lettered, with the same payload and metadata, in the
// same trace, and with a note of where it comes from. The dead letter itself
// stays in its own queue, where it can be requeued.
//
// The new task is a part of the commit that dead-letters the old one. There is
// always both or neither, whatever happens to the leader, and nothing has to be
// tried again.

// What becomes of a dead letter whose topic names a dead-letter topic. These are
// the outcomes of codeq_dead_letter_routes_total.
const (
	// routeCopied: the queue of that topic has a new task.
	routeCopied = "copied"
	// routeNoTopic: the tenant has no such topic. Until v0.7.0 every topic had
	// to name one and nothing came of it, so many name a queue without a
	// consumer, which copies would fill for good.
	routeNoTopic = "no_topic"
	// routeAbsolute: that topic takes tasks with a deadline only (ADR 0010).
	routeAbsolute = "absolute_expiry"
	// routeCircle: the payload has been in that queue.
	routeCircle = "circle"
)

// deadLetterRoute is what a batch does with a dead letter besides keeping it.
// The zero value belongs to a queue whose topic names no dead-letter topic.
type deadLetterRoute struct {
	outcome string
	// source is the dead letter and ref the topic its own topic names.
	source *domain.Task
	ref    string
	// copied is the new task and seq the sequence of its pending entry. There
	// is none unless the outcome is routeCopied.
	copied *domain.Task
	seq    uint64
}

// stageRoute adds to b a task for the dead-letter topic of the queue of t, which
// has just failed, if there is one to add. A payload with an absolute deadline
// must not outlive it, so it goes nowhere. Where policies are not enforced no
// queue has a dead-letter topic (policyFor).
func (d *DB) stageRoute(b *pebbledb.Batch, t *domain.Task, now time.Time) (deadLetterRoute, error) {
	ctx := context.Background()
	if t.ExpiresAt != nil {
		return deadLetterRoute{}, nil
	}
	own, err := d.policyFor(ctx, t.Command, t.TenantID)
	if err != nil || own.DeadLetterTopicRef == "" || own.AbsoluteExpiry {
		return deadLetterRoute{}, err
	}
	route := deadLetterRoute{source: t, ref: own.DeadLetterTopicRef}
	topic, exists, err := d.topicPolicy(ctx, t.TenantID, route.ref)
	switch {
	case err != nil:
		return deadLetterRoute{}, err
	case !exists:
		route.outcome = routeNoTopic
		return route, nil
	case topic.AbsoluteExpiry:
		route.outcome = routeAbsolute
		return route, nil
	case hasBeenIn(t, route.ref):
		route.outcome = routeCircle
		return route, nil
	}
	policy := topic.WithDefaults(d.policyDefaults)
	route.outcome, route.seq = routeCopied, d.NextSeq()
	route.copied = &domain.Task{
		ID:                d.routedID(t.ID, now),
		Command:           routedCommand(t, route.ref),
		Payload:           t.Payload,
		Metadata:          t.Metadata,
		TraceParent:       t.TraceParent,
		TraceState:        t.TraceState,
		Priority:          policy.LowestPriority(),
		MaxAttempts:       policy.MaxAttempts,
		Status:            domain.StatusPending,
		LastKnownLocation: domain.LocationPending,
		TenantID:          t.TenantID,
		CreatedAt:         now,
		UpdatedAt:         now,
		DeadLetter:        originOf(t, now),
	}
	return route, d.stageCopy(b, route, now)
}

func (d *DB) stageCopy(b *pebbledb.Batch, route deadLetterRoute, now time.Time) error {
	t := route.copied
	body, err := sonic.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal routed task: %w", err)
	}
	return errors.Join(
		b.Set(KeyTask(t.ID), body, nil),
		b.Set(KeyPending(t.Command, t.TenantID, t.Priority, route.seq, t.ID), nil, nil),
		d.stageTimeEntry(b, t, now),
	)
}

// originOf describes the task t, which failed at the given time, for the copy
// that is made of it.
func originOf(t *domain.Task, failedAt time.Time) *domain.DeadLetter {
	origin := &domain.DeadLetter{SourceCommand: t.Command, TaskID: t.ID, Attempts: t.Attempts, Error: t.Error, FailedAt: failedAt}
	if before := t.DeadLetter; before != nil {
		origin.Path = append(slices.Clone(before.Path), before.SourceCommand)
	}
	return origin
}

// hasBeenIn reports whether the payload of t is or was in the queue of a topic,
// itself or in the tasks that t is a copy of. A copy never goes back, so none
// goes around in a circle: PUT refuses one, but a topic from before v0.7.0 can
// be part of it, and a policy can change while its tasks are on their way.
func hasBeenIn(t *domain.Task, topic string) bool {
	queues := []domain.Command{t.Command}
	if origin := t.DeadLetter; origin != nil {
		queues = append(append(queues, origin.SourceCommand), origin.Path...)
	}
	return slices.ContainsFunc(queues, func(cmd domain.Command) bool {
		return strings.ToLower(topicOf(cmd, t.TenantID)) == topic
	})
}

// routedCommand names the queue of a topic the way t names its own: a command
// that carries the tenant in front leads to one that does too.
func routedCommand(t *domain.Task, topic string) domain.Command {
	return domain.Command(strings.TrimSuffix(string(t.Command), topicOf(t.Command, t.TenantID)) + topic)
}

// routedTasks is the namespace of the IDs that routing derives.
var routedTasks = uuid.MustParse("6f0c1d0e-5a5e-4c1b-9d8e-0a7f3b0c2d41")

// routedID derives the ID of the task that is made of the dead letter id, which
// failed at the given time. It belongs to this shard, because a task and all of
// its entries are on the shard of its ID.
func (d *DB) routedID(id string, failedAt time.Time) string {
	for n := 0; ; n++ {
		derived := uuid.NewSHA1(routedTasks, fmt.Appendf(nil, "%s/%d/%d", id, failedAt.UnixNano(), n)).String()
		if d.owns == nil || d.owns(derived) {
			return derived
		}
	}
}

// announceRoute follows the commit of a dead letter: it counts the route and
// makes the copy claimable, or says in the log why there is none.
func (d *DB) announceRoute(route deadLetterRoute) {
	if route.outcome == "" {
		return
	}
	metrics.DeadLetterRoutesTotal.WithLabelValues(string(route.source.Command), route.outcome).Inc()
	if route.copied == nil {
		d.warnUnrouted(route)
		return
	}
	if d.onRouted != nil {
		d.onRouted(route)
	}
}

// unroutedReasons explains the outcomes without a copy.
var unroutedReasons = map[string]string{
	routeNoTopic:  "the tenant has no topic with that name",
	routeAbsolute: "that topic takes tasks with a deadline only",
	routeCircle:   "the task comes from the queue of that topic",
}

func (d *DB) warnUnrouted(route deadLetterRoute) {
	topic := topicName{tenant: route.source.TenantID, name: strings.ToLower(topicOf(route.source.Command, route.source.TenantID))}
	if !d.unrouted.warns(topic, time.Now()) {
		return
	}
	slog.Warn("codeq: the deadLetterTopicRef of a topic has no effect, its dead letters are in its own queue only",
		"event", "codeq_dead_letters_unrouted", "tenant", topic.tenant, "topic", topic.name,
		"deadLetterTopicRef", route.ref, "reason", unroutedReasons[route.outcome])
}

// unroutedWarnEvery is how long the log is silent about a topic after a warning.
const unroutedWarnEvery = time.Hour

// topicWarnings remembers the topics the log has warned of lately. All shards
// of a node have one between them.
type topicWarnings struct {
	mu   sync.Mutex
	last map[topicName]time.Time
}

func newTopicWarnings() *topicWarnings { return &topicWarnings{last: map[topicName]time.Time{}} }

// warns reports whether it is time for a warning of the topic.
func (w *topicWarnings) warns(topic topicName, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	maps.DeleteFunc(w.last, func(_ topicName, at time.Time) bool { return now.Sub(at) >= unroutedWarnEvery })
	if _, silent := w.last[topic]; silent {
		return false
	}
	w.last[topic] = now
	return true
}
