package pebble

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// shardLeader is a worldLeader whose writes all end with err while that is set. If
// lost is set too the write is applied all the same: the leader did not learn what
// became of it, and its term is over.
type shardLeader struct {
	*worldLeader
	err  error
	lost bool
}

func (l *shardLeader) Replicate(repr []byte) error {
	if l.err != nil && !l.lost {
		return l.err
	}
	if err := l.worldLeader.Replicate(repr); err != nil {
		return err
	}
	if l.lost {
		l.epoch.Add(1)
	}
	return l.err
}

// newLedFanned is newFannedWith on a node with Raft and three shards.
func newLedFanned(t *testing.T, quota int64, names ...string) (*fanned, []*shardLeader) {
	t.Helper()
	dbs, leaders := make([]*DB, 3), make([]*shardLeader, 3)
	for i := range dbs {
		dbs[i] = openTestDB(t)
		leaders[i] = &shardLeader{worldLeader: newWorldLeader(t, dbs[i])}
		dbs[i].AttachReplicator(leaders[i])
	}
	return newFannedOver(t, dbs, quota, names...), leaders
}

// halfWay publishes a message that reaches audit, and not billing and search,
// because the shard with the copy for billing fails. It returns the message.
func halfWay(f *fanned, leaders []*shardLeader) fanout.Message {
	f.t.Helper()
	m := message(f.idFor([]string{"audit"}, []string{"billing"}, []string{"search"}))
	leader := leaders[f.tasks.shardOf(m.ID+":billing")]
	leader.err = errors.New("disk on fire")
	f.incomplete(m, 1, leader.err.Error())
	leader.err = nil
	return m
}

// incomplete publishes a message that reaches audit and nobody else, and requires
// an error that says so. The error names the reason for the log. It returns what the
// publisher is told.
func (f *fanned) incomplete(m fanout.Message, stored int, reason string) string {
	f.t.Helper()
	out, err := f.publisher.Publish(f.t.Context(), m)
	if receivers(out) != "audit" || out.Stored != stored {
		f.t.Errorf("published %+v, want %d copies stored of the one for audit", out, stored)
	}
	var hint domain.LeaderHint
	if domain.CodeOf(err) != domain.ErrPublishIncomplete.Code || !strings.Contains(err.Error(), reason) {
		f.t.Errorf("%v; want publish_incomplete, because of %q", err, reason)
	}
	if errors.As(err, &hint) {
		f.t.Errorf("%v sends the request to another node, although it has changed something", err)
	}
	return domain.AsError(err).Message
}

// When a shard fails some subscriptions can have the message and others not. The
// publisher hears that, and as soon as the shard works again a repeat stores the
// rest. No subscription gets the message twice, whatever became of the write that
// failed.
func TestPublishStopsHalfWay(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error // nil when another node leads the shard by then
		lost   bool
		reason string
		left   int // copies that the repeat stores
	}{
		"another node leads the shard": {nil, false, "not leader", 2},
		"the shard fails":              {errors.New("disk on fire"), false, "disk on fire", 2},
		"the write never came through": {domain.ErrOutcomeUnknown, false, "outcome_unknown", 2},
		"the write came through":       {domain.ErrOutcomeUnknown, true, "outcome_unknown", 1},
	} {
		t.Run(name, func(t *testing.T) {
			// One place in each queue is enough: a publish that fails gives back what
			// it has taken.
			f, leaders := newLedFanned(t, 1, "audit", "billing", "search")
			m := message(f.idFor([]string{"audit"}, []string{"billing"}, []string{"search"}))
			billing := leaders[f.tasks.shardOf(m.ID+":billing")]
			billing.err, billing.lost = tc.err, tc.lost
			leaders[f.tasks.shardOf(m.ID+":audit")].after = func() { billing.follower.Store(tc.err == nil) }
			f.incomplete(m, 1, tc.reason)
			if tc.err != nil && !tc.lost {
				f.incomplete(m, 0, tc.reason)
			}
			billing.err, billing.lost = nil, false
			billing.follower.Store(false)
			out := f.publish(m)
			if receivers(out) != "audit billing search" || out.Stored != tc.left || !out.Repeated {
				t.Errorf("the repeat: %+v, want %d copies stored", out, tc.left)
			}
			if out = f.publish(m); receivers(out) != "audit billing search" || out.Stored != 0 {
				t.Errorf("the repeat of a message that is complete: %+v", out)
			}
			for _, sub := range []string{"audit", "billing", "search"} {
				f.requireCopy(m, sub, sharing(f.tasks, m.ID, "audit", "billing", "search"))
			}
			f.requireCounted("at the end")
		})
	}
}

// The first publish has decided who gets a message, and a repeat only completes it.
func TestRepeatCompletesTheMessage(t *testing.T) {
	names := []string{"audit", "billing", "search"}
	for name, tc := range map[string]struct {
		since func(f *fanned)
		want  string
	}{
		"there is another subscription":            {func(f *fanned) { f.subscribe("late", nil) }, "audit billing search"},
		"a filter does not let it through anymore": {func(f *fanned) { f.subscribe("billing", map[string]string{"region": "us"}) }, "audit billing search"},
		"a filter lets it through now":             {func(f *fanned) { f.subscribe("us-only", nil) }, "audit billing search"},
		"a subscription without it was deleted":    {func(f *fanned) { f.unsubscribe("billing") }, "audit search"},
		// The first publish found three, and its one copy says so, also when the
		// subscription that got it is gone (#1005).
		"the subscription with it was deleted": {func(f *fanned) { f.unsubscribe("audit") }, "audit billing search"},
		"the subscription with it was deleted, and another has come": {func(f *fanned) {
			f.unsubscribe("audit")
			f.subscribe("late", nil)
		}, "audit billing search"},
		"the topic has other priorities": {func(f *fanned) {
			topic := mustTopic(f.t, "acme", 0, testNow)
			topic.Policy.PriorityTiers = []int{5}
			storeTopic(f.t, f.topics, topic)
		}, "audit billing search"},
	} {
		t.Run(name, func(t *testing.T) {
			f, leaders := newLedFanned(t, 0, names...)
			f.subscribe("us-only", map[string]string{"region": "us"})
			m := halfWay(f, leaders)
			tc.since(f)
			for i, stored := range []int{strings.Count(tc.want, " "), 0} {
				if out := f.publish(m); receivers(out) != tc.want || out.Stored != stored || !out.Repeated {
					t.Errorf("repeat %d: %+v, want %d copies stored of those for %s", i, out, stored, tc.want)
				}
			}
			if got := len(f.stored()); got != strings.Count(tc.want, " ")+1 {
				t.Errorf("%d copies are stored, want those for %s", got, tc.want)
			}
		})
	}
}

// While something keeps a repeat from completing the message, the answer goes on
// to say that it is incomplete. A copy that can never have its ID is another matter.
func TestRepeatThatCannotCompleteTheMessage(t *testing.T) {
	f, leaders := newLedFanned(t, 1, "audit", "billing", "search")
	m := halfWay(f, leaders)
	if _, err := f.create("another", "events:billing"); err != nil {
		t.Fatal(err)
	}
	const full = "events:billing: 1 tasks wait"
	if told := f.incomplete(m, 0, full); !strings.Contains(told, full) {
		t.Errorf("%q does not tell the publisher which queue is full", told)
	}
	if _, ok, err := f.tasks.Claim(t.Context(), "w", []domain.Command{"events:billing"}, 60, 10, 5, "acme"); err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}

	f.refuseCreates()
	f.incomplete(m, 0, domain.ErrStorageCapacity.Message)
	for _, db := range f.shards {
		db.SetCreateAdmission(nil)
	}

	if _, err := f.create(m.ID+":billing", "jobs"); err != nil {
		t.Fatal(err)
	}
	out, err := f.publisher.Publish(t.Context(), m)
	if !errors.Is(err, domain.ErrTaskIDConflict) || receivers(out) != "audit" || out.Stored != 0 {
		t.Errorf("another task has the ID of a copy: %+v, %v", out, err)
	}
	f.requireCounted("at the end")
}

// A node begins only what it can finish: it has to lead every shard that gets a
// copy, and for a message that the publisher named every shard there is, because a
// copy of an earlier publish can be on any of them. While nothing is stored the error
// stays what it is, so the request can go to another node.
func TestPublishNeedsTheShardsOfItsCopies(t *testing.T) {
	f, leaders := newLedFanned(t, 0, "audit", "billing")
	f.subscribe("us-only", map[string]string{"region": "us"})
	m := message(f.idFor([]string{"audit"}, []string{"billing"}))
	audit, billing := f.tasks.shardOf(m.ID+":audit"), f.tasks.shardOf(m.ID+":billing")
	var hint domain.LeaderHint

	leaders[billing].follower.Store(true)
	for _, named := range []bool{true, false} {
		m.Named = named
		f.refused(m, ErrNotLeader, fmt.Sprintf("another node leads the shard of billing, named=%v", named))
		if _, err := f.publisher.Publish(t.Context(), m); !errors.As(err, &hint) {
			t.Errorf("%v does not say who leads", err)
		}
	}
	leaders[billing].follower.Store(false)

	leaders[audit].err = fmt.Errorf("replicate: %w", domain.ErrOutcomeUnknown)
	f.refused(m, domain.ErrOutcomeUnknown, "nobody knows whether the first copy is stored")
	leaders[audit].err = nil

	// The copy for us-only would be in the third shard. A message that the server
	// has named was never published before, so nobody has to look there.
	m.ID, m.Named = f.idFor([]string{"audit"}, []string{"billing"}, []string{"us-only"}), false
	third := leaders[f.tasks.shardOf(m.ID+":us-only")]
	third.follower.Store(true)
	if out, err := f.publisher.Publish(t.Context(), m); err != nil || receivers(out) != "audit billing" {
		t.Errorf("another node leads a shard that gets nothing: %+v, %v", out, err)
	}
	// One that the publisher named may have been published before, to a subscription
	// that is gone, and the copy for that one can be there.
	named := f.messageOn("named", map[string]int{"audit": f.tasks.shardOf(m.ID + ":audit"), "billing": f.tasks.shardOf(m.ID + ":billing")})
	f.refused(named, ErrNotLeader, "another node leads a shard that gets nothing of a message with an ID of the publisher's")
	if _, err := f.publisher.Publish(t.Context(), named); !errors.As(err, &hint) {
		t.Errorf("%v does not say who leads", err)
	}
	third.follower.Store(false)
	if out := f.publish(named); receivers(out) != "audit billing" || out.Stored != 2 {
		t.Errorf("the node leads every shard again: %+v", out)
	}
}

// A repeat that cannot look at a shard does not answer with the tasks that it sees on
// the others: the copy for a subscription that is gone can be on that one.
func TestRepeatAnswersNothingWithoutEveryShard(t *testing.T) {
	f, leaders := newLedFanned(t, 0, "audit", "billing")
	m := f.messageOn("m", map[string]int{"audit": 0, "billing": 2})
	first := f.publish(m)
	f.unsubscribe("billing")
	leaders[2].follower.Store(true)
	out, err := f.publisher.Publish(t.Context(), m)
	if !errors.Is(err, ErrNotLeader) || len(out.Tasks) != 0 {
		t.Errorf("another node leads the shard with the copy for the subscription that is gone: %+v, %v", out, err)
	}
	leaders[2].follower.Store(false)
	if again := f.publish(m); !slices.Equal(again.Tasks, first.Tasks) || again.Stored != 0 {
		t.Errorf("the repeat is answered %+v, want the tasks of %+v", again, first)
	}
}

// With several shards a copy that is gone looks like one that was never stored,
// unless one that was stored later is left.
func TestRepeatAfterTheLastCopiesAreGone(t *testing.T) {
	f := newFanned(t, 3, "audit", "billing")
	id := f.idFor([]string{"audit"}, []string{"billing"})
	f.publish(message(id))
	f.remove(id + ":audit")
	if out := f.publish(message(id)); receivers(out) != "audit billing" || out.Stored != 0 {
		t.Errorf("the copy that was stored first is gone: %+v", out)
	}
	f = newFanned(t, 3, "audit", "billing")
	f.publish(message(id))
	f.remove(id + ":billing")
	if out := f.publish(message(id)); receivers(out) != "audit billing" || out.Stored != 1 {
		t.Errorf("the copy that was stored last is gone: %+v", out)
	}
	if _, err := f.tasks.Get(t.Context(), id+":billing"); err != nil {
		t.Errorf("the repeat has not stored it again: %v", err)
	}
}

// While a snapshot replaces the state of a shard its reads fail. A publish does not
// take that for a topic without subscriptions, and a repeat not for a copy that is
// missing, or it would give the message to others than the first one.
func TestAReadThatFailsHidesNothingFromAPublish(t *testing.T) {
	for name, published := range map[string]bool{"a new message": false, "a repeat that completes a message": true} {
		t.Run(name, func(t *testing.T) {
			f := newFanned(t, 3, "audit", "billing")
			for n, failed := 1, true; failed; n++ {
				m := f.messageOn(fmt.Sprintf("m%d", n), map[string]int{"audit": 1, "billing": 2})
				if published {
					f.publish(m)
					f.remove(fanout.CopyID(m.ID, "billing"))
					f.subscribe("late", nil)
				}
				heal := failLook(int64(n), f.shards...)
				out, err := f.publisher.Publish(t.Context(), m)
				failed = heal()
				switch {
				case err == nil && receivers(out) != "audit billing":
					t.Errorf("after read %d has failed the publish answers with the copies for %q", n, receivers(out))
				case failed && (errors.Is(err, domain.ErrLeaderUnavailable) || errors.Is(err, domain.ErrPublishIncomplete)): // the publisher repeats it
				case err != nil:
					t.Errorf("after read %d has failed: %v", n, err)
				}
				if again := f.publish(m); receivers(again) != "audit billing" || len(f.stored()) != 2*n {
					t.Errorf("after read %d has failed a repeat answers with the copies for %q, and %d are stored, want two of each message", n, receivers(again), len(f.stored()))
				}
				f.unsubscribe("late")
			}
		})
	}
}
