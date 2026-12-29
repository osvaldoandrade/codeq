package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	outboxTenant = "acme"
	outboxHook   = "https://user:pw@receiver.example/hook?token=s3cret"
	outboxBody   = `{"tenantId":"acme"}`
)

// outboxEpoch is when the callbacks of these tests are due. Some of the bytes of
// its milliseconds are slashes, like those that separate the parts of a key.
var outboxEpoch = time.UnixMilli(0x012f2f2f2f2f).UTC()

// outboxFixture is an outbox with tasks that have ended.
type outboxFixture struct {
	db     *DB
	outbox *Outbox
	// noted are the lanes that the store has announced.
	noted []callback.LaneDue
}

func newOutboxFixture(t *testing.T) *outboxFixture {
	t.Helper()
	f := &outboxFixture{db: openTestDB(t)}
	f.outbox = NewOutbox(f.db)
	f.outbox.clock = func() time.Time { return outboxEpoch }
	f.outbox.OnOwed(func(lane callback.Lane, dueAt time.Time) {
		f.noted = append(f.noted, callback.LaneDue{Lane: lane, DueAt: dueAt})
	})
	return f
}

// owe stores the callback of a failed task, due at the given time, and the task.
func (f *outboxFixture) owe(t *testing.T, tenant, taskID, webhook string, due time.Time) callback.Delivery {
	t.Helper()
	ended := domain.Task{
		ID: taskID, TenantID: tenant, Command: domain.CmdGenerateMaster, Webhook: webhook, Status: domain.StatusInProgress,
		CreatedAt: outboxEpoch.Add(-time.Hour), UpdatedAt: outboxEpoch,
	}
	id := callback.EventID(&ended)
	ended.Status = domain.StatusFailed
	event := callback.NewEvent(id, &ended, coretask.ReasonMaxAttempts, nil, due.Add(-time.Second))
	owed := callback.NewDelivery(event, &ended, due)
	b := f.db.Batch()
	defer b.Close()
	body := strings.Replace(outboxBody, outboxTenant, tenant, 1)
	if err := errors.Join(stageOwed(b, &owed), b.Set(keyOutboxBody(id), []byte(body), nil), f.db.CommitBatch(b)); err != nil {
		t.Fatal(err)
	}
	f.store(t, &ended)
	return owed
}

// store writes a task without asking whether that may be.
func (f *outboxFixture) store(t *testing.T, task *domain.Task) {
	t.Helper()
	row, err := json.Marshal(task)
	if err == nil {
		err = f.db.Set(KeyTask(task.ID), row)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (f *outboxFixture) due(t *testing.T, lane callback.Lane, from, now time.Time, limit int, known ...string) (ids []string, next time.Time) {
	t.Helper()
	owed, next, err := f.outbox.Due(lane, from, now, limit, func(id string) bool { return slices.Contains(known, id) })
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range owed {
		if string(o.Body) == "" || o.Webhook == "" {
			t.Errorf("callback %s is %+v", o.ID, o)
		}
		ids = append(ids, o.TaskID)
	}
	return ids, next
}

func (f *outboxFixture) list(t *testing.T, tenant string, state callback.State) (ids []string) {
	t.Helper()
	page, err := f.outbox.List(context.Background(), tenant, state, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range page.Deliveries {
		ids = append(ids, d.TaskID)
	}
	return ids
}

// outboxKeys counts the keys of the outbox.
func outboxKeys(t *testing.T, db *DB) int {
	t.Helper()
	n := 0
	for key := range storeContents(t, db) {
		if strings.HasPrefix(key, namespace+"outbox/") {
			n++
		}
	}
	return n
}

func TestKeyOfAPendingCallback(t *testing.T) {
	t.Parallel()
	for _, tenant := range []string{"", outboxTenant, "due", "a-b-0"} {
		for _, id := range []string{"evt-0123456789abcdef-t-1", "evt-0123456789abcdef-a.b:c@d+e"} {
			for _, at := range []time.Time{outboxEpoch, time.UnixMilli(0).UTC(), time.Date(2026, 12, 25, 10, 0, 0, 999_000_000, time.UTC)} {
				d := callback.Delivery{ID: id, TenantID: tenant, Webhook: outboxHook, DueAt: at.Add(999 * time.Microsecond), OccurredAt: at.Add(-time.Hour)}
				if at.UnixMilli() == 0 {
					d.OccurredAt = at
				}
				key := keyOutboxDue(&d)
				if read := readOwedKey(key); read.Lane != d.Lane() || !read.DueAt.Equal(at) || read.eventID != id || !occurredAt(key).Equal(d.OccurredAt) {
					t.Errorf("%q is read as %+v, want the lane %+v at %s", key, read, d.Lane(), at)
				}
			}
		}
	}
}

// TestLanesAreFoundWithoutTheirCallbacks: a page names every lane once, whatever
// is in it.
func TestLanesAreFoundWithoutTheirCallbacks(t *testing.T) {
	t.Parallel()
	f := newOutboxFixture(t)
	first := map[callback.Lane]time.Time{}
	for i := range 40 {
		tenant := []string{outboxTenant, "umbrella", ""}[i%3]
		at := outboxEpoch.Add(time.Duration(100-i) * time.Second)
		d := f.owe(t, tenant, "t-"+strconv.Itoa(i), fmt.Sprintf("https://receiver-%d.example/%d", i%4, i), at)
		first[d.Lane()] = at // each one is due before those from before
	}
	for _, limit := range []int{1, 5, 12, 100} {
		seen := map[callback.Lane]time.Time{}
		var after callback.Lane
		for more := true; more; {
			var lanes []callback.LaneDue
			var err error
			if lanes, more, err = f.outbox.Lanes(after, limit); err != nil || len(lanes) > limit || len(lanes) == 0 {
				t.Fatalf("%d lanes in a page of %d, %v", len(lanes), limit, err)
			}
			for _, lane := range lanes {
				if _, again := seen[lane.Lane]; again {
					t.Errorf("lane %+v is in two pages", lane)
				}
				seen[lane.Lane], after = lane.DueAt, lane.Lane
			}
		}
		if len(first) != 12 || len(seen) != len(first) {
			t.Fatalf("found %d lanes, want %d", len(seen), len(first))
		}
		for lane, at := range first {
			if !seen[lane].Equal(at) {
				t.Errorf("lane %+v is due at %s, want %s", lane, seen[lane], at)
			}
		}
	}
	empty := newOutboxFixture(t)
	if lanes, more, err := empty.outbox.Lanes(callback.Lane{}, 10); len(lanes) != 0 || more || err != nil {
		t.Fatalf("an empty outbox has the lanes %v, %v, %v", lanes, more, err)
	}
}

func TestDueFollowsTheTime(t *testing.T) {
	t.Parallel()
	f := newOutboxFixture(t)
	at := func(seconds int) time.Time { return outboxEpoch.Add(time.Duration(seconds) * time.Second) }
	var lane callback.Lane
	ids := map[string]string{}
	for _, n := range []int{3, 1, 4, 0, 2} {
		d := f.owe(t, outboxTenant, "t-"+strconv.Itoa(n), outboxHook, at(n))
		lane, ids[d.TaskID] = d.Lane(), d.ID
	}
	f.owe(t, outboxTenant, "elsewhere", "https://other.example/hook", at(0))
	f.owe(t, "umbrella", "of-another-tenant", outboxHook, at(0))
	for name, tc := range map[string]struct {
		from, now time.Time
		limit     int
		known     []string
		want      string
		next      time.Time
	}{
		"everything":               {at(0), at(9), 10, nil, "t-0 t-1 t-2 t-3 t-4", time.Time{}},
		"what is due":              {at(0), at(2), 10, nil, "t-0 t-1 t-2", at(3)},
		"nothing is due yet":       {at(0), at(-1), 10, nil, "", at(0)},
		"as many as wanted":        {at(0), at(9), 2, nil, "t-0 t-1", at(2)},
		"from a time on":           {at(2), at(9), 10, nil, "t-2 t-3 t-4", time.Time{}},
		"without the ones known":   {at(0), at(9), 2, []string{ids["t-0"], ids["t-2"]}, "t-1 t-3", at(4)},
		"all are known":            {at(3), at(9), 2, []string{ids["t-3"], ids["t-4"]}, "", time.Time{}},
		"behind the last callback": {at(5), at(9), 2, nil, "", time.Time{}},
	} {
		got, next := f.due(t, lane, tc.from, tc.now, tc.limit, tc.known...)
		if strings.Join(got, " ") != tc.want || !next.Equal(tc.next) {
			t.Errorf("%s: %v and then %s, want %q and then %s", name, got, next, tc.want, tc.next)
		}
	}
}

// TestAnUnreadableCallbackHoldsNobodyUp: the ones behind it in its lane are
// delivered, and somebody who lists the callbacks sees the others.
func TestAnUnreadableCallbackHoldsNobodyUp(t *testing.T) {
	t.Parallel()
	f := newOutboxFixture(t)
	broken := f.owe(t, outboxTenant, "t-0", outboxHook, outboxEpoch)
	f.owe(t, outboxTenant, "t-1", outboxHook, outboxEpoch.Add(time.Second))
	if err := f.db.Set(keyOutboxDue(&broken), []byte(`{"id":`)); err != nil {
		t.Fatal(err)
	}
	if got, next := f.due(t, broken.Lane(), outboxEpoch, outboxEpoch.Add(time.Minute), 1); !slices.Equal(got, []string{"t-1"}) || !next.IsZero() {
		t.Errorf("due are %v and then %s", got, next)
	}
	if got := f.list(t, outboxTenant, callback.StatePending); !slices.Equal(got, []string{"t-1"}) {
		t.Errorf("listed are %v", got)
	}
	if n := outboxKeys(t, f.db); n != 4 {
		t.Errorf("%d keys are left, want all of them", n)
	}
}

func TestOutcomeOfAnAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newOutboxFixture(t)
	d := f.owe(t, outboxTenant, "t-1", outboxHook, outboxEpoch)
	policy := callback.Policy{MaxAttempts: 9, Window: time.Hour}
	next, _ := policy.After(d, &callback.Failure{Reason: "answered 503"}, outboxEpoch, time.Minute)

	if settled, err := f.outbox.Postpone(ctx, d, next); !settled || err != nil {
		t.Fatalf("postpone: %v, %v", settled, err)
	}
	if got, due := f.due(t, d.Lane(), outboxEpoch, outboxEpoch, 10); len(got) != 0 || !due.Equal(next.DueAt) {
		t.Fatalf("a postponed callback is among %v, the next one is due at %s", got, due)
	}
	owed, _, err := f.outbox.Due(d.Lane(), outboxEpoch, next.DueAt, 10, func(string) bool { return false })
	if err != nil || len(owed) != 1 || owed[0].Delivery != next || string(owed[0].Body) != outboxBody {
		t.Fatalf("the next attempt gets %+v, %v, want %+v", owed, err, next)
	}

	// Whatever comes from the attempt before it is void: the entry is another one.
	for name, late := range map[string]func() (bool, error){
		"delivered": func() (bool, error) { return f.outbox.Delivered(ctx, d) },
		"postponed": func() (bool, error) { return f.outbox.Postpone(ctx, d, next) },
		"given up": func() (bool, error) {
			settled, kept, err := f.outbox.GiveUp(ctx, d, next)
			return settled || kept, err
		},
		// Another leader with a slower clock had the callback due at the same time.
		"delivered at the time of another attempt": func() (bool, error) {
			same := next
			same.Attempts++
			return f.outbox.Delivered(ctx, same)
		},
	} {
		before := storeContents(t, f.db)
		if settled, err := late(); settled || err != nil {
			t.Errorf("late, %s: %v, %v", name, settled, err)
		}
		if after := storeContents(t, f.db); len(after) != len(before) || after[string(keyOutboxDue(&next))] == "" {
			t.Errorf("late, %s: the store changed", name)
		}
	}

	if settled, err := f.outbox.Delivered(ctx, next); !settled || err != nil {
		t.Fatalf("delivered: %v, %v", settled, err)
	}
	if n := outboxKeys(t, f.db); n != 0 {
		t.Fatalf("a callback that has arrived leaves %d keys", n)
	}
	if settled, err := f.outbox.Delivered(ctx, next); settled || err != nil {
		t.Fatalf("delivered again: %v, %v", settled, err)
	}
}

// TestACallbackIsGivenUpToItsTask: it stays with the task, and without the task
// nothing stays. Until that is committed nobody can remove the task, and the same
// goes for the way back.
func TestACallbackIsGivenUpToItsTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		change func(*domain.Task) // nil removes the task
		kept   bool
	}{
		"the task is there":           {func(*domain.Task) {}, true},
		"the task runs again":         {func(t *domain.Task) { t.Status = domain.StatusPending }, true},
		"the task is gone":            {nil, false},
		"another task has its ID":     {func(t *domain.Task) { t.CreatedAt = t.CreatedAt.Add(1) }, false},
		"another tenant has a task":   {func(t *domain.Task) { t.TenantID = "umbrella" }, false},
		"the task has a deadline now": {func(t *domain.Task) { at := outboxEpoch.Add(time.Hour); t.ExpiresAt = &at }, true},
	} {
		f := newOutboxFixture(t)
		d := f.owe(t, outboxTenant, "t-1", outboxHook, outboxEpoch)
		task, err := f.db.absoluteTaskRow("t-1")
		if err != nil {
			t.Fatal(err)
		}
		if tc.change != nil {
			tc.change(task)
			f.store(t, task)
		} else if err := f.db.Delete(KeyTask("t-1")); err != nil {
			t.Fatal(err)
		}
		deadline := tc.change != nil && task.ExpiresAt != nil
		commits := 0
		f.db.onWrite = func() {
			commits++
			if stripe, free := tryStripe(f.db, "t-1"), tryLock(&f.db.absoluteMu); stripe || free == deadline {
				t.Errorf("%s: the task can be removed meanwhile", name)
			}
		}
		given, _ := callback.Policy{MaxAttempts: 1, Window: time.Hour}.After(d, &callback.Failure{Reason: "answered 410"}, outboxEpoch, 0)
		settled, kept, err := f.outbox.GiveUp(ctx, d, given)
		if !settled || kept != tc.kept || err != nil || commits != 1 {
			t.Errorf("%s: settled %v, kept %v, %v in %d commits", name, settled, kept, err, commits)
		}
		if got := f.list(t, outboxTenant, callback.StatePending); len(got) != 0 {
			t.Errorf("%s: %v is still pending", name, got)
		}
		want := 0
		if tc.kept {
			want = 2 // the entry and the body
		}
		if n := outboxKeys(t, f.db); n != want {
			t.Errorf("%s: %d keys are left, want %d", name, n, want)
		}
		if err := f.outbox.Redeliver(ctx, outboxTenant, d.ID); (err == nil) != tc.kept || err == nil && commits != 2 {
			t.Errorf("%s: redeliver: %v after %d commits", name, err, commits)
		}
		if !tryStripe(f.db, "t-1") || !tryLock(&f.db.absoluteMu) {
			t.Fatalf("%s: a lock is still held", name)
		}
	}
}

// tryLock reports whether nobody holds mu.
func tryLock(mu *sync.Mutex) bool {
	free := mu.TryLock()
	if free {
		mu.Unlock()
	}
	return free
}

// tryStripe reports whether nobody holds the stripe of a task.
func tryStripe(db *DB, taskID string) bool { return tryLock(&db.stripes.mu[db.stripes.of(taskID)]) }

func TestListOfCallbacks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newOutboxFixture(t)
	var pending, failed []string
	for i := range 7 {
		id := "t-" + strconv.Itoa(i)
		d := f.owe(t, outboxTenant, id, outboxHook, outboxEpoch.Add(time.Duration(i)*time.Second))
		f.owe(t, "umbrella", "u-"+strconv.Itoa(i), outboxHook, outboxEpoch)
		if i%2 == 0 {
			pending = append(pending, id)
			continue
		}
		failed = append(failed, id)
		if _, kept, err := f.outbox.GiveUp(ctx, d, d); err != nil || !kept {
			t.Fatalf("give up: %v, %v", kept, err)
		}
	}
	for state, want := range map[callback.State][]string{callback.StatePending: pending, callback.StateFailed: failed} {
		for limit := 1; limit <= 5; limit++ {
			var got []string
			cursor := ""
			for {
				page, err := f.outbox.List(ctx, outboxTenant, state, limit, cursor)
				if err != nil || len(page.Deliveries) > limit {
					t.Fatalf("%s: a page of %d with %d callbacks, %v", state, limit, len(page.Deliveries), err)
				}
				for _, d := range page.Deliveries {
					got = append(got, d.TaskID)
				}
				if cursor = page.NextCursor; cursor == "" {
					break
				}
				// A cursor is worth nothing in the listing of another tenant.
				if _, err := f.outbox.List(ctx, "umbrella", state, limit, cursor); !errors.Is(err, domain.ErrInvalidCursor) {
					t.Fatalf("another tenant goes on with the cursor: %v", err)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s callbacks in pages of %d: %v, want %v", state, limit, got, want)
			}
		}
	}
	if _, err := f.outbox.List(ctx, outboxTenant, callback.StateFailed, 1, "%%"); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Errorf("a cursor that is none: %v", err)
	}
	if got := f.list(t, "nobody", callback.StatePending); len(got) != 0 {
		t.Errorf("a tenant without callbacks has %v", got)
	}

	backlog, err := f.outbox.Backlog(ctx)
	if err != nil || backlog.Pending != len(pending)+7 || backlog.Failed != len(failed) || !backlog.Oldest.Equal(outboxEpoch.Add(-time.Second)) {
		t.Errorf("the backlog is %+v, %v", backlog, err)
	}
}

func TestRedeliver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newOutboxFixture(t)
	d := f.owe(t, outboxTenant, "t-1", outboxHook, outboxEpoch.Add(-48*time.Hour))
	waiting := f.owe(t, outboxTenant, "t-2", outboxHook, outboxEpoch.Add(time.Hour))
	given, _ := callback.Policy{MaxAttempts: 1, Window: time.Hour}.After(d, &callback.Failure{Reason: "answered 410"}, outboxEpoch, 0)
	if _, kept, err := f.outbox.GiveUp(ctx, d, given); err != nil || !kept {
		t.Fatalf("give up: %v, %v", kept, err)
	}

	for name, ask := range map[string]struct{ tenant, id string }{
		"another tenant":                    {"umbrella", d.ID},
		"another tenant, a pending one":     {"umbrella", waiting.ID},
		"an ID that names no event":         {outboxTenant, "t-1"},
		"no ID":                             {outboxTenant, ""},
		"another end of the task":           {outboxTenant, "evt-0000000000000000-t-1"},
		"the end of a task that is unknown": {outboxTenant, "evt-0000000000000000-t-3"},
	} {
		if err := f.outbox.Redeliver(ctx, ask.tenant, ask.id); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: %v, want not found", name, err)
		}
	}
	if len(f.noted) != 0 {
		t.Fatalf("a refused redelivery announces %v", f.noted)
	}

	if err := f.outbox.Redeliver(ctx, outboxTenant, d.ID); err != nil {
		t.Fatal(err)
	}
	if want := []callback.LaneDue{{Lane: d.Lane(), DueAt: outboxEpoch}}; !slices.Equal(f.noted, want) {
		t.Fatalf("announced %v, want %v", f.noted, want)
	}
	owed, _, err := f.outbox.Due(d.Lane(), outboxEpoch, outboxEpoch, 10, func(string) bool { return false })
	if err != nil || len(owed) != 1 || owed[0].Delivery != given.Again(outboxEpoch) || string(owed[0].Body) != outboxBody {
		t.Fatalf("the redelivery is %+v, %v, want %+v", owed, err, given.Again(outboxEpoch))
	}
	if got := f.list(t, outboxTenant, callback.StateFailed); len(got) != 0 {
		t.Fatalf("%v is still listed as failed", got)
	}

	// Asking once more, or for one that was never given up, changes nothing.
	before := countWrites(f.db)
	for _, id := range []string{d.ID, waiting.ID} {
		if err := f.outbox.Redeliver(ctx, outboxTenant, id); err != nil || before.Load() != 0 {
			t.Errorf("redeliver a pending callback: %v after %d writes", err, before.Load())
		}
	}
}

// callbackCases: the previous leader changed what the server owes a producer.
func callbackCases() []gateCase {
	ctx := context.Background()
	var d callback.Delivery
	pending := func(v *voter) []callback.Owed {
		owed, err := readPending(NewOutbox(v.db))
		if err != nil {
			return nil
		}
		return owed
	}
	ended := func(r *gateRun) {
		r.before.db.SetCallbackOutbox(func() bool { return true })
		_, err := r.before.tasks.Enqueue(ctx, gateCommand, `{}`, 0, outboxHook, 1, "", "", "t1", time.Time{}, gateTenant)
		r.must(err)
		r.before.claim(r.t, gateWorker)
		_, err = r.before.tasks.Nack(ctx, "t1", gateWorker, gateTenant, coretask.Nack{Reason: "broken"}, coretask.Limits{MaxAttempts: 1})
		r.must(err)
		d = pending(r.before)[0].Delivery
	}
	givenUp := func(r *gateRun) {
		_, kept, err := NewOutbox(r.before.db).GiveUp(ctx, d, d)
		if r.must(err); !kept {
			r.t.Fatal("the callback is gone")
		}
	}
	return []gateCase{
		{name: "callback of a task that ended", acked: ended, act: func(r *gateRun) {
			_, err := NewOutbox(r.after.db).Leadership(ctx)
			if r.must(err); len(pending(r.after)) != 1 {
				r.t.Fatal("the new leader delivers without the callbacks of the one before")
			}
		}},
		{name: "outcome of a delivery that began before", first: ended, acked: givenUp, act: func(r *gateRun) {
			if settled, err := NewOutbox(r.after.db).Delivered(ctx, d); err != nil || settled {
				r.t.Fatalf("the outcome counts although another leader gave the callback up: %v, %v", settled, err)
			}
		}},
		{name: "redelivery of a callback", first: ended, acked: givenUp, act: func(r *gateRun) {
			if err := NewOutbox(r.after.db).Redeliver(ctx, gateTenant, d.ID); err != nil || len(pending(r.after)) != 1 {
				r.t.Fatalf("redeliver: %v, pending are %+v", err, pending(r.after))
			}
		}},
	}
}

// TestOutboxOfAFollower: only the leader answers for callbacks, and a leadership
// has a name that the next one does not have.
func TestOutboxOfAFollower(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFailover(t)
	before, after := NewOutbox(f.before.db), NewOutbox(f.after.db)
	first, err := before.Leadership(ctx)
	if err != nil || !before.Leads(first) || before.Leads(first+1) {
		t.Fatalf("the leader: leadership %d, %v", first, err)
	}
	if _, err := after.Leadership(ctx); !errors.Is(err, ErrNotLeader) || after.Leads(0) {
		t.Fatalf("the follower: %v", err)
	}
	d := callback.Delivery{ID: "evt-0123456789abcdef-t-1", TaskID: "t-1", Webhook: outboxHook}
	if _, err := after.Delivered(ctx, d); !errors.Is(err, ErrNotLeader) {
		t.Errorf("an outcome on a follower: %v", err)
	}
	if err := after.Redeliver(ctx, outboxTenant, d.ID); !errors.Is(err, ErrNotLeader) {
		t.Errorf("a redelivery on a follower: %v", err)
	}
	f.elect()
	if before.Leads(first) {
		t.Error("the old leader still leads")
	}
	second, err := after.Leadership(ctx)
	if err != nil || !after.Leads(second) || second == first {
		t.Fatalf("the new leader: leadership %d after %d, %v", second, first, err)
	}
}

// TestOutboxOfAClosedStore: a delivery that ends after the server has closed its
// stores gets an answer and no panic.
func TestOutboxOfAClosedStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	outbox := NewOutbox(db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	d := callback.Delivery{ID: "evt-0123456789abcdef-t-1", TaskID: "t-1", Webhook: outboxHook}
	_, _, lanes := outbox.Lanes(callback.Lane{}, 1)
	_, _, due := outbox.Due(d.Lane(), time.Time{}, outboxEpoch, 1, func(string) bool { return false })
	_, delivered := outbox.Delivered(ctx, d)
	_, _, given := outbox.GiveUp(ctx, d, d)
	_, backlog := outbox.Backlog(ctx)
	for name, err := range map[string]error{"lanes": lanes, "due": due, "delivered": delivered, "given up": given, "backlog": backlog} {
		if !errors.Is(err, ErrClosed) {
			t.Errorf("%s: %v, want %v", name, err, ErrClosed)
		}
	}
}
