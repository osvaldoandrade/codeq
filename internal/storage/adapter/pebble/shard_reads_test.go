package pebble

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The shards of a store have leaders of their own. A node that stood still can have
// lost one of them, which it has not heard of, and lead the others without a doubt.
// What it reads from that one is old, and a write to another one succeeds.

// takeOver makes the second node lead the shard. The first one still takes itself for
// the leader, until it writes or asks the others.
func (f *failover) takeOver() {
	f.before.repl.deposed.Store(true)
	f.after.lead(2)
}

// twoNodes are the topic "events" of "acme" on two nodes with three shards. The first
// node leads them all, and has its barriers behind it.
func twoNodes(t *testing.T, names ...string) (groups []*failover, first, second *fanned) {
	t.Helper()
	groups = newShardedFailover(t, 3).groups
	serve := func(voterOf func(*failover) *voter) *fanned {
		f, repos := &fanned{t: t}, make([]*TaskRepository, len(groups))
		for i, group := range groups {
			v := voterOf(group)
			f.shards, repos[i] = append(f.shards, v.db), v.tasks
		}
		f.topics, f.tasks = NewTopicStore(f.shards[0], f.shards[1:]...), mustShardedTasks(repos)
		f.publisher = NewPublisher(f.topics, repos...)
		return f
	}
	first = serve(func(f *failover) *voter { return f.before })
	second = serve(func(f *failover) *voter { return f.after })
	for _, repo := range first.tasks.shards {
		if err := repo.EnsureLeaderDispatch(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	storeTopic(t, first.topics, mustTopic(t, "acme", 0, testNow))
	for _, name := range names {
		first.subscribe(name, nil)
	}
	return groups, first, second
}

// messageOn returns a message with a copy for each of these subscriptions on the
// shard that is named. Its ID begins with the prefix.
func (f *fanned) messageOn(prefix string, shards map[string]int) fanout.Message {
	f.t.Helper()
	for n := range 1000 {
		m, found := message(fmt.Sprintf("%s-%d", prefix, n)), true
		for name, shard := range shards {
			found = found && f.tasks.shardOf(fanout.CopyID(m.ID, name)) == shard
		}
		if found {
			return m
		}
	}
	f.t.Fatalf("no message has its copies on %v", shards)
	return fanout.Message{}
}

// asked returns how often the first node has asked the others whether it leads a shard.
func asked(groups []*failover) [3]int64 {
	return [3]int64{groups[0].before.repl.rounds.Load(), groups[1].before.repl.rounds.Load(), groups[2].before.repl.rounds.Load()}
}

// Another node has the catalog and has acknowledged a subscription. The node that has
// lost it does not know the subscription, and its publish would answer that everybody
// has the message.
func TestPublishConfirmsTheCatalogBeforeItWritesElsewhere(t *testing.T) {
	for _, named := range []bool{true, false} {
		for shard, rounds := range [][3]int64{{0, 0, 0}, {1, 0, 0}} {
			t.Run(fmt.Sprintf("named %v, the copy on shard %d", named, shard), func(t *testing.T) {
				groups, first, second := twoNodes(t, "billing")
				m := first.messageOn("m", map[string]int{"billing": shard})
				m.Named = named
				groups[0].takeOver()
				second.subscribe("audit", nil)

				first.refused(m, ErrNotLeader, "another node leads the catalog")
				if named && shard == 0 {
					// It has looked for the message on the two other shards too.
					rounds = [3]int64{0, 1, 1}
				}
				if got := asked(groups); got != rounds {
					t.Errorf("the node asked %v times, want %v: a write to the catalog's own shard fails by itself", got, rounds)
				}
			})
		}
	}
}

// While the node leads them all, it asks only about a shard that it has read and that
// does not get the first copy. A message that the publisher named is looked for on
// every shard.
func TestPublishAsksAboutTheShardsItHasRead(t *testing.T) {
	groups, first, _ := twoNodes(t, "audit", "billing")
	for name, tc := range map[string]struct {
		copies map[string]int
		named  bool
		asked  [3]int64
	}{
		"the first copy is with the catalog":          {map[string]int{"audit": 0, "billing": 1}, false, [3]int64{}},
		"no copy is with the catalog":                 {map[string]int{"audit": 1, "billing": 2}, false, [3]int64{1, 0, 0}},
		"named, and the first is with the catalog":    {map[string]int{"audit": 0, "billing": 1}, true, [3]int64{0, 1, 1}},
		"named, and no copy is with the catalog":      {map[string]int{"audit": 1, "billing": 2}, true, [3]int64{1, 0, 1}},
		"named, and both copies are with the catalog": {map[string]int{"audit": 0, "billing": 0}, true, [3]int64{0, 1, 1}},
	} {
		m, before := first.messageOn(name, tc.copies), asked(groups)
		m.Named = tc.named
		if out := first.publish(m); out.Stored != 2 {
			t.Errorf("%s: published %+v", name, out)
		}
		got := asked(groups)
		for i := range got {
			got[i] -= before[i]
		}
		if got != tc.asked {
			t.Errorf("%s: the node asked %v times, want %v", name, got, tc.asked)
		}
	}
}

// The first publish decides who gets a message, and its copies say who that was. A
// repeat that cannot see them, because another node leads their shard, would give the
// message to subscriptions that did not get it then.
func TestRepeatConfirmsTheShardsItLooksIn(t *testing.T) {
	groups, first, second := twoNodes(t, "billing")
	m := first.messageOn("m", map[string]int{"billing": 2, "audit": 1})
	groups[2].takeOver()
	// The node that leads the shard has given the message to billing.
	copied := m.Copy(first.subscribed("billing"), fanout.Recipients{{"billing"}}, testNow)
	if _, err := second.tasks.shards[2].EnqueueNamed(t.Context(), copied.ID, copied.Command, copied.Payload, 0, "", 5, testNow, "acme"); err != nil {
		t.Fatal(err)
	}
	first.subscribe("audit", nil)
	first.refused(m, ErrNotLeader, "another node leads the shard with the copy")
	if got := asked(groups); got[2] != 1 {
		t.Errorf("the node asked %v times, want once about the shard it has lost", got)
	}
}

// What a publish has read belongs to one leadership of each shard. When this node has lost
// a shard since then, and leads it again, another node can have stored the same message
// there or deleted a subscription, and what was read does not say so.
func TestAPublishBelongsToOneLeadership(t *testing.T) {
	for name, tc := range map[string]struct {
		copies map[string]int // their shards, audit's first
		lost   int            // the shard that is lost and won back
		stored int            // how many copies are stored by then
	}{
		"the shard with the subscriptions": {map[string]int{"audit": 0, "billing": 1}, 0, 0},
		"a shard that only gets a copy":    {map[string]int{"audit": 1, "billing": 2}, 1, 0},
		"the shard that is written last":   {map[string]int{"audit": 0, "billing": 1}, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			// One place in each queue is enough: a publish that fails gives back what it
			// has taken.
			f, leaders := newLedFanned(t, 1, "audit", "billing")
			m := f.messageOn("m", tc.copies)
			winBack := func() { leaders[tc.lost].epoch.CompareAndSwap(1, 2) }
			if tc.stored == 0 {
				f.shards[tc.lost].SetCreateAdmission(func() error { winBack(); return nil })
				f.refused(m, ErrNotLeader, "the shard was lost before the first copy was written")
			} else {
				leaders[tc.copies["audit"]].after = winBack
				f.incomplete(m, tc.stored, "not leader")
			}
			if out := f.publish(m); receivers(out) != "audit billing" || out.Stored != 2-tc.stored {
				t.Errorf("the repeat: %+v, want %d copies stored", out, 2-tc.stored)
			}
			f.requireCounted("at the end")
		})
	}
}

// subscribed returns a subscription of the topic.
func (f *fanned) subscribed(name string) queuetopic.Subscription {
	f.t.Helper()
	sub, err := f.topics.GetSubscription(f.t.Context(), "acme", "events", name)
	if err != nil {
		f.t.Fatal(err)
	}
	return sub
}

// The queue of a subscription is spread over the shards. A node that has lost one of
// them finds no task there, although one waits, and must not delete the subscription.
func TestDeletionConfirmsTheShardsThatLookEmpty(t *testing.T) {
	const queue = domain.Command("events:billing")
	groups, first, second := twoNodes(t, "billing")
	groups[1].takeOver()
	waiting := first.messageOn("m", map[string]int{"billing": 1}).ID + ":billing"
	if _, err := second.tasks.shards[1].EnqueueNamed(t.Context(), waiting, queue, `{}`, 0, "", 5, testNow, "acme"); err != nil {
		t.Fatal(err)
	}
	remove := func(f *fanned) error {
		return f.topics.DeleteSubscription(t.Context(), "acme", "events", "billing", func(ctx context.Context) error {
			if out, err := f.tasks.PurgeQueue(ctx, queue, "acme", domain.QueueStateReady, 0); err != nil || out.Remaining {
				t.Errorf("the queue is %+v, %v; want it empty in the old store", out, err)
			}
			return nil
		})
	}
	if err := remove(first); !errors.Is(err, ErrNotLeader) {
		t.Errorf("the deletion on a node that has lost a shard: %v, want %v", err, ErrNotLeader)
	}
	first.subscribed("billing") // it is still there

	// The node that leads all of them deletes it, and asks about the shards that the
	// deletion is not written to.
	groups, first, _ = twoNodes(t, "billing")
	if err := remove(first); err != nil {
		t.Fatal(err)
	}
	if got := asked(groups); got != [3]int64{0, 1, 1} {
		t.Errorf("the node asked %v times, want once about each shard without the catalog", got)
	}
}

// A queue that cannot be read is not an empty one, and its subscription stays.
func TestAReadThatFailsDeletesNoSubscription(t *testing.T) {
	const queue = domain.Command("events:billing")
	f := newFanned(t, 3, "billing")
	f.publish(f.messageOn("m", map[string]int{"billing": 1}))
	for n, failed := int64(1), true; failed; n++ {
		heal := failLook(n, f.shards...)
		err := f.topics.DeleteSubscription(t.Context(), "acme", "events", "billing", func(ctx context.Context) error {
			out, err := f.tasks.PurgeQueue(ctx, queue, "acme", domain.QueueStateReady, 0)
			if err == nil && out.Remaining {
				err = domain.ErrSubscriptionInUse
			}
			return err
		})
		if failed = heal(); !errors.Is(err, domain.ErrSubscriptionInUse) && (!failed || !errors.Is(err, domain.ErrLeaderUnavailable)) {
			t.Errorf("after read %d has failed the deletion of a subscription with a task says %v", n, err)
		}
		f.subscribed("billing") // it is still there
	}
}

// A publish that has stored every task that it answers with keeps its answer when the
// node loses all of its shards. That goes for a shard that it only passed the gate of,
// to count the tasks for a quota. So does a repeat that has stored a part: before its
// write it has asked a majority about every other shard, after it had read them. An
// answer without a write waits for a majority.
func TestAPublishThatStoredItsAnswerIsNotRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		names []string
		// earlier publishes the message before, and gone deletes one of its copies
		// since.
		earlier bool
		gone    string
		stored  int
		stands  bool
	}{
		"a new message":                     {[]string{"audit", "billing"}, false, "", 2, true},
		"a repeat that completes a message": {[]string{"audit", "billing"}, true, "billing", 1, true},
		"a repeat that stores nothing":      {[]string{"audit", "billing"}, true, "", 0, false},
		"a message that nobody receives":    {nil, false, "", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			groups := newShardedFailover(t, 3).groups
			dbs, led := make([]*DB, len(groups)), make([]leadership.Group, len(groups))
			for i, group := range groups {
				dbs[i], led[i] = group.before.db, group.before.db
			}
			f := newFannedOver(t, dbs, 10, tc.names...)
			m := f.messageOn("m", map[string]int{"audit": 0, "billing": 1})
			if tc.earlier {
				f.publish(m)
			}
			if tc.gone != "" {
				f.remove(fanout.CopyID(m.ID, tc.gone))
			}
			groups[2].before.lead(3) // its tasks have to be counted again

			ctx, req := leadership.Begin(t.Context(), led)
			if out, err := f.publisher.Publish(ctx, m); err != nil || out.Stored != tc.stored {
				t.Fatalf("published %+v, %v; want %d copies stored", out, err, tc.stored)
			}
			for _, group := range groups {
				group.takeOver()
			}
			if err := req.Confirm(ctx); (err == nil) != tc.stands || err != nil && !refusedAsNotLeader(err) {
				t.Errorf("the answer after all shards are lost: %v, want it to stand: %v", err, tc.stands)
			}
		})
	}
}

// A repeat that stores nothing has looked at every shard, and its answer waits for a
// majority of each. The copy for a subscription that is gone can be on a shard that
// gets nothing else of the message, and a node that has lost that shard would answer
// with the tasks of the others.
func TestARepeatWaitsForEveryShardItHasLookedAt(t *testing.T) {
	for lost := range 3 {
		t.Run(fmt.Sprintf("shard %d is lost", lost), func(t *testing.T) {
			groups := newShardedFailover(t, 3).groups
			dbs, led := make([]*DB, len(groups)), make([]leadership.Group, len(groups))
			for i, group := range groups {
				dbs[i], led[i] = group.before.db, group.before.db
			}
			f := newFannedOver(t, dbs, 0, "audit", "billing")
			m := f.messageOn("m", map[string]int{"audit": 0, "billing": 1})
			f.publish(m)

			ctx, req := leadership.Begin(t.Context(), led)
			if out, err := f.publisher.Publish(ctx, m); err != nil || receivers(out) != "audit billing" || out.Stored != 0 {
				t.Fatalf("the repeat: %+v, %v", out, err)
			}
			groups[lost].takeOver()
			if err := req.Confirm(ctx); err == nil || !refusedAsNotLeader(err) {
				t.Errorf("the answer after shard %d is lost: %v, want it refused", lost, err)
			}
		})
	}
}
