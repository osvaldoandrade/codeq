package pebble

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

// The tests in this file hold the callbacks of tasks with an absolute deadline to
// ADR 0010. Once it has passed, nothing is left of what the producer and the worker
// have put into the task. The producer hears all the same how the task has ended.

// contentKeys counts the callbacks that are stored with their content.
func contentKeys(t *testing.T, db *DB) (n int) {
	t.Helper()
	for key := range storeContents(t, db) {
		if strings.HasPrefix(key, pOutboxContent) {
			n++
		}
	}
	return n
}

// requireNoContent fails the test if the store has anything of what the tasks of an
// endingFixture had in them.
func requireNoContent(t *testing.T, db *DB, when string) {
	t.Helper()
	for key, value := range storeContents(t, db) {
		for _, content := range []string{endingNote, failureText, cancelReason, "for the worker only", `"result":{`} {
			if strings.Contains(value, content) {
				t.Errorf("%s: %q still holds %q", when, key, content)
			}
		}
	}
}

// endBeforeDeadline ends a task that has an hour until its deadline.
func endBeforeDeadline(t *testing.T, f *endingFixture, by change) callback.Owed {
	t.Helper()
	from := inHand(absoluteTestTopic)
	if by.name == cancelIt.name {
		from = unclaimed(absoluteTestTopic, 0)
	}
	task := from(t, f)
	if err := by.run(f.changeFixture, changed{task.ID, task.Command}); err != nil {
		t.Fatal(err)
	}
	for _, owed := range pendingOf(t, f.outbox) {
		if owed.TaskID == task.ID {
			return owed
		}
	}
	t.Fatalf("the end of %s is owed to nobody", task.ID)
	return callback.Owed{}
}

func TestAnAttemptAfterTheDeadlineHasNoContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, end := range []change{completeIt, batchIt, failIt, cancelIt} {
		f := newEndingFixture(t, true)
		owed := endBeforeDeadline(t, f, end)
		whole := readEvent(t, owed.Body)
		if whole.ContentExpired || whole.Task.Metadata["note"] != endingNote || whole.Error == "" && whole.Result == nil {
			t.Errorf("%s: before the deadline the event is %s", end.name, owed.Body)
		}
		if again := pendingOf(t, f.outbox); len(again) != 1 || string(again[0].Body) != string(owed.Body) {
			t.Errorf("%s: another attempt before the deadline gets %+v", end.name, again)
		}

		f.skew += time.Hour
		late := pendingOf(t, f.outbox)
		if len(late) != 1 || late[0].Delivery != owed.Delivery {
			t.Fatalf("%s: after the deadline %d callbacks are pending", end.name, len(late))
		}
		bare := readEvent(t, late[0].Body)
		if !bare.ContentExpired || len(bare.Task.Metadata) != 0 || bare.Result != nil || bare.Error != "" {
			t.Errorf("%s: after the deadline the event is %s", end.name, late[0].Body)
		}
		if bare.ID != whole.ID || bare.Type != whole.Type || !bare.OccurredAt.Equal(whole.OccurredAt) || bare.Task.ID != whole.Task.ID || bare.Task.Status != whole.Task.Status {
			t.Errorf("%s: the event is another one after the deadline: %s, before it %s", end.name, late[0].Body, owed.Body)
		}
		if end.name != failIt.name { // its task is there until a sweep
			requireNoContent(t, f.db, end.name+", after the attempt")
		}
		if settled, err := f.outbox.Delivered(ctx, late[0].Delivery); !settled || err != nil || outboxKeys(t, f.db) != 0 {
			t.Errorf("%s: a callback that has arrived leaves %d keys, %v", end.name, outboxKeys(t, f.db), err)
		}
	}
}

// TestTheSweepRemovesTheContent, also of the callbacks for which it is no attempt's
// turn, and leaves the content alone whose deadline is still to come.
func TestTheSweepRemovesTheContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newEndingFixture(t, true)
	early := endBeforeDeadline(t, f, completeIt)
	given := endBeforeDeadline(t, f, failIt)
	if _, kept, err := f.outbox.GiveUp(ctx, given.Delivery, given.Delivery); err != nil || !kept {
		t.Fatalf("give up: %v, %v", kept, err)
	}
	f.skew += 30 * time.Minute
	later := endBeforeDeadline(t, f, completeIt)
	n := countWrites(f.db)
	if _, err := f.reaper.ttlSweep(ctx); err != nil || contentKeys(t, f.db) != 3 || n.Load() != 0 {
		t.Fatalf("a sweep before every deadline leaves %d of 3 contents after %d commits, %v", contentKeys(t, f.db), n.Load(), err)
	}

	f.skew += 31 * time.Minute
	if _, err := f.reaper.ttlSweep(ctx); err != nil || contentKeys(t, f.db) != 1 {
		t.Fatalf("a sweep after two of three deadlines leaves %d contents, %v", contentKeys(t, f.db), err)
	}
	// The callback that was given up went with its task.
	if owed := pendingOf(t, f.outbox); len(owed) != 2 || outboxKeys(t, f.db) != 5 {
		t.Fatalf("%d callbacks are pending in %d keys, want 2 in 5", len(owed), outboxKeys(t, f.db))
	} else if whole, bare := readEvent(t, owed[1].Body), readEvent(t, owed[0].Body); whole.ID != later.ID || whole.ContentExpired || bare.ID != early.ID || !bare.ContentExpired {
		t.Errorf("pending are %s and %s", owed[0].Body, owed[1].Body)
	}

	f.skew += 30 * time.Minute
	n = countWrites(f.db)
	for range 2 {
		if _, err := f.reaper.ttlSweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n.Load() != 1 {
		t.Errorf("two sweeps after the last deadline made %d commits, want one", n.Load())
	}
	requireNoContent(t, f.db, "after the last deadline")
}

// TestARedeliveryKeepsToTheDeadline: a callback that somebody asks for again has its
// content for as long as before.
func TestARedeliveryKeepsToTheDeadline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newEndingFixture(t, true)
	owed := endBeforeDeadline(t, f, failIt)
	if _, kept, err := f.outbox.GiveUp(ctx, owed.Delivery, owed.Delivery); err != nil || !kept {
		t.Fatalf("give up: %v, %v", kept, err)
	}
	if err := f.outbox.Redeliver(ctx, countTenant, owed.ID); err != nil {
		t.Fatal(err)
	}
	for _, expired := range []bool{false, true} {
		again := pendingOf(t, f.outbox)
		if len(again) != 1 || !again[0].ContentUntil.Equal(owed.ContentUntil) || readEvent(t, again[0].Body).ContentExpired != expired {
			t.Errorf("past the deadline (%v) the redelivery is %+v", expired, again)
		}
		f.skew += time.Hour
	}
}

// TestContentKeepsToTheTopic: an owner that shortens the retention of a topic or
// hides its old tasks means their callbacks as well. A topic that is gone has no rule
// any more, so that the deadline of the task counts.
func TestContentKeepsToTheTopic(t *testing.T) {
	t.Parallel()
	broken := errors.New("the catalog cannot be read")
	for name, tc := range map[string]struct {
		topic func(created time.Time) (queuetopic.Policy, error)
		open  bool
		err   error
	}{
		"the same policy": {func(time.Time) (queuetopic.Policy, error) {
			return queuetopic.Policy{AbsoluteExpiry: true, RetentionSeconds: 7200}, nil
		}, true, nil},
		"a shorter retention": {func(time.Time) (queuetopic.Policy, error) {
			return queuetopic.Policy{AbsoluteExpiry: true, RetentionSeconds: 60}, nil
		}, false, nil},
		"a floor above it": {func(at time.Time) (queuetopic.Policy, error) {
			return queuetopic.Policy{AbsoluteExpiry: true, RetentionSeconds: 7200, VisibilityFloor: &at}, nil
		}, false, nil},
		"no deadlines any more": {func(time.Time) (queuetopic.Policy, error) { return queuetopic.Policy{RetentionSeconds: 60}, nil }, true, nil},
		"no topic any more":     {func(time.Time) (queuetopic.Policy, error) { return queuetopic.Policy{}, &queuetopic.NotFoundError{} }, true, nil},
		"nobody knows":          {func(time.Time) (queuetopic.Policy, error) { return queuetopic.Policy{}, broken }, true, broken},
	} {
		f := newEndingFixture(t, true)
		owed := endBeforeDeadline(t, f, completeIt)
		f.skew += 2 * time.Minute
		f.db.SetTopicPolicyReader(expiryPolicyReader(func(_ context.Context, tenant, name string) (queuetopic.Topic, error) {
			policy, err := tc.topic(owed.TaskCreatedAt)
			return queuetopic.Topic{TenantID: tenant, TopicName: name, UpdatedAt: time.Now(), Policy: policy}, err
		}))
		now, err := readPending(f.outbox)
		if !errors.Is(err, tc.err) || err == nil && (len(now) != 1 || readEvent(t, now[0].Body).ContentExpired == tc.open) {
			t.Errorf("%s: pending are %+v, %v", name, now, err)
		}
		if n := contentKeys(t, f.db); (n == 1) != tc.open {
			t.Errorf("%s: %d contents are stored", name, n)
		}
	}
}

// TestContentGoesOnlyAfterItsDeadline: the sweep has times in milliseconds and may be
// one of them late, but never early.
func TestContentGoesOnlyAfterItsDeadline(t *testing.T) {
	t.Parallel()
	for _, until := range []time.Time{outboxEpoch, outboxEpoch.Add(999 * time.Microsecond), time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)} {
		key := string(keyOutboxContent(until, "evt-0123456789abcdef-t-1"))
		for after, gone := range map[time.Duration]bool{-time.Hour: false, 0: false, time.Millisecond: true, time.Hour: true} {
			if lower, upper := contentBefore(until.Add(after)); (string(lower) <= key && key < string(upper)) != gone {
				t.Errorf("%s after %s the sweep takes the content: %v, want %v", after, until, !gone, gone)
			}
		}
	}
}
