package pebble

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// actAs returns a context in which an administrator of tenant does action, and
// the entry of that action.
func actAs(t *testing.T, tenant string, action audit.Action) (context.Context, *audit.Entry) {
	t.Helper()
	entry := audit.Open(audit.Subject{TenantID: tenant, Actor: "ops", Action: action, Target: "it", RequestID: "req-1"}, true, time.Now)
	return audit.NewContext(t.Context(), entry), entry
}

// wholeTrail returns every record of the shards, the newest first.
func wholeTrail(t *testing.T, shards ...*DB) []audit.Record {
	t.Helper()
	page, err := NewAuditStore(shards...).List(t.Context(), audit.Query{AllTenants: true, Limit: paging.MaxSize})
	if err != nil || page.NextCursor != "" {
		t.Fatalf("read the trail: %v, cursor %q", err, page.NextCursor)
	}
	return page.Records
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// oneBatchAction is an administrative action that is one commit. prepare brings
// the store to where the action has something to do and returns the action.
type oneBatchAction struct {
	name    string
	action  audit.Action
	prepare func(t *testing.T, db *DB) func(ctx context.Context) error
	// before, after and detail are what the record says besides who did it.
	before, after int64
	detail        string
}

func putTopic(t *testing.T, db *DB, consumers int) func(context.Context) error {
	t.Helper()
	store, topic := NewTopicStore(db), mustTopic(t, dlqTenant, consumers, testNow)
	return func(ctx context.Context) error { _, _, _, err := store.Upsert(ctx, topic); return err }
}

// putSubscription stores a subscription of the topic that putTopic stores.
func putSubscription(t *testing.T, db *DB, attempts int) func(context.Context) error {
	t.Helper()
	must(t, putTopic(t, db, 1))
	store, sub := NewTopicStore(db), subscriptionOf(t, dlqTenant, "billing", attempts, testNow)
	return func(ctx context.Context) error { _, _, err := store.UpsertSubscription(ctx, sub); return err }
}

// deleteSubscription removes what putSubscription stores, and up to limit dead
// letters of its queue before that.
func deleteSubscription(db *DB, limit int) func(context.Context) error {
	store, repo := NewTopicStore(db), NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	return func(ctx context.Context) error {
		return store.DeleteSubscription(ctx, dlqTenant, "events", "billing", func(ctx context.Context) error {
			_, err := repo.PurgeQueue(ctx, "events:billing", dlqTenant, domain.QueueStateDLQ, limit)
			return err
		})
	}
}

func putSchedule(t *testing.T, db *DB, spec schedule.Spec) func(context.Context) error {
	t.Helper()
	store, sc := NewScheduleStore(db), mustSchedule(t, dlqTenant, "sync", spec, testNow)
	return func(ctx context.Context) error { _, _, err := store.Upsert(ctx, sc); return err }
}

func must(t *testing.T, act func(context.Context) error) {
	t.Helper()
	if err := act(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func openQueueStates(t *testing.T, db *DB) *QueueStateStore {
	t.Helper()
	states, err := OpenQueueStateStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func oneBatchActions() []oneBatchAction {
	deleteTopic := func(db *DB) func(context.Context) error {
		return func(ctx context.Context) error { return NewTopicStore(db).Delete(ctx, dlqTenant, "events") }
	}
	deleteSchedule := func(db *DB) func(context.Context) error {
		return func(ctx context.Context) error { return NewScheduleStore(db).Delete(ctx, dlqTenant, "sync") }
	}
	return []oneBatchAction{
		{"create a topic", audit.TopicUpsert, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			return putTopic(t, db, 1)
		}, 0, 1, ""},
		{"change a topic", audit.TopicUpsert, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			must(t, putTopic(t, db, 1))
			return putTopic(t, db, 2)
		}, 1, 2, ""},
		{"delete a topic", audit.TopicDelete, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			must(t, putTopic(t, db, 1))
			must(t, putTopic(t, db, 2))
			return deleteTopic(db)
		}, 2, 0, ""},
		{"create a subscription", audit.SubscriptionUpsert, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			return putSubscription(t, db, 1)
		}, 0, 1, ""},
		{"change a subscription", audit.SubscriptionUpsert, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			must(t, putSubscription(t, db, 1))
			return putSubscription(t, db, 2)
		}, 1, 2, ""},
		{"delete a subscription", audit.SubscriptionDelete, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			must(t, putSubscription(t, db, 1))
			return deleteSubscription(db, 0)
		}, 1, 0, `{"purged":0}`},
		{"create a schedule", audit.ScheduleUpsert, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			return putSchedule(t, db, schedule.Spec{Priority: 1})
		}, 0, 1, `{"command":"SYNC","paused":false}`},
		{"pause a schedule", audit.ScheduleUpsert, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			must(t, putSchedule(t, db, schedule.Spec{Priority: 1}))
			return putSchedule(t, db, schedule.Spec{Priority: 1, Paused: true})
		}, 1, 2, `{"command":"SYNC","paused":true}`},
		{"delete a schedule", audit.ScheduleDelete, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			must(t, putSchedule(t, db, schedule.Spec{}))
			return deleteSchedule(db)
		}, 1, 0, ""},
		// Nobody can say which version a damaged entry had. It is deleted, and
		// the trail says so.
		{"delete a schedule that does not decode", audit.ScheduleDelete, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			if err := db.Set(scheduleKey(schedule.PhysicalID(dlqTenant, "sync")), []byte("{")); err != nil {
				t.Fatal(err)
			}
			return deleteSchedule(db)
		}, 0, 0, ""},
		{"pause a queue", audit.QueuePause, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			states := openQueueStates(t, db)
			return func(ctx context.Context) error {
				_, _, err := states.Pause(ctx, dlqCmd, dlqTenant, domain.QueuePause{PauseReason: "the service notes it"})
				return err
			}
		}, 0, 0, ""},
		{"resume a queue", audit.QueueResume, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			states := openQueueStates(t, db)
			if _, _, err := states.Pause(t.Context(), dlqCmd, dlqTenant, domain.QueuePause{}); err != nil {
				t.Fatal(err)
			}
			return func(ctx context.Context) error { _, err := states.Resume(ctx, dlqCmd, dlqTenant); return err }
		}, 0, 0, ""},
		{"send a callback again", audit.CallbackRedeliver, func(t *testing.T, db *DB) func(context.Context) error {
			t.Helper()
			outbox, given := aCallbackGivenUp(t, db)
			return func(ctx context.Context) error { return outbox.Redeliver(ctx, dlqTenant, given.ID) }
		}, 0, 0, `{"taskId":"t-unheard"}`},
		{"requeue a task", audit.TaskRequeue, onTask(aDeadLetter, doRequeue), 0, 0, `{"command":"GENERATE_MASTER"}`},
		{"delete a ready task", audit.TaskDelete, onTask(aReadyTask, doDelete), 0, 0, `{"command":"GENERATE_MASTER","status":"PENDING"}`},
		{"delete a delayed task", audit.TaskDelete, onTask(aDelayedTask, doDelete), 0, 0, `{"command":"GENERATE_MASTER","status":"PENDING"}`},
		{"delete a dead letter", audit.TaskDelete, onTask(aDeadLetter, doDelete), 0, 0, `{"command":"GENERATE_MASTER","status":"FAILED"}`},
		// The scheduler notes the command and the reason of a cancel.
		{"cancel a ready task", audit.TaskCancel, onTask(aReadyTask, doCancel), 0, 0, `{"status":"PENDING"}`},
		{"cancel a delayed task", audit.TaskCancel, onTask(aDelayedTask, doCancel), 0, 0, `{"status":"PENDING"}`},
		{"cancel a task with a deadline", audit.TaskCancel, onTask(anExpiringTask, doCancel), 0, 0, `{"status":"PENDING"}`},
		{"cancel a task that a worker holds", audit.TaskCancel, onTask(aHeldTask, doCancel), 0, 0, `{"status":"IN_PROGRESS"}`},
	}
}

// onTask prepares a task with create and returns what act does with it.
func onTask(create func(*testing.T, *TaskRepository) *domain.Task, act func(context.Context, *TaskRepository, *domain.Task) error) func(*testing.T, *DB) func(context.Context) error {
	return func(t *testing.T, db *DB) func(context.Context) error {
		t.Helper()
		repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
		task := create(t, repo)
		return func(ctx context.Context) error { return act(ctx, repo, task) }
	}
}

// aCallbackGivenUp is the callback of a task, which nobody has heard.
func aCallbackGivenUp(t *testing.T, db *DB) (*Outbox, callback.Delivery) {
	t.Helper()
	f := &outboxFixture{db: db, outbox: NewOutbox(db)}
	owed := f.owe(t, dlqTenant, "t-unheard", outboxHook, outboxEpoch)
	if _, kept, err := f.outbox.GiveUp(t.Context(), owed, owed); err != nil || !kept {
		t.Fatalf("give up: %v, %v", kept, err)
	}
	return f.outbox, owed
}

func aReadyTask(t *testing.T, repo *TaskRepository) *domain.Task {
	t.Helper()
	return enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
}

func aDelayedTask(t *testing.T, repo *TaskRepository) *domain.Task {
	t.Helper()
	return enqueueTask(t, repo, 0, time.Now().Add(time.Hour), dlqTenant)
}

func aDeadLetter(t *testing.T, repo *TaskRepository) *domain.Task {
	t.Helper()
	return deadLetter(t, repo, dlqCmd, dlqTenant, 0)
}

func aHeldTask(t *testing.T, repo *TaskRepository) *domain.Task {
	t.Helper()
	waiting := aReadyTask(t, repo)
	if task, ok := claimOne(t, repo); !ok || task.ID != waiting.ID {
		t.Fatalf("claimed %+v, want %s", task, waiting.ID)
	}
	return waiting
}

// anExpiringTask is a waiting task whose every key goes when it ends.
func anExpiringTask(t *testing.T, repo *TaskRepository) *domain.Task {
	t.Helper()
	attachAbsolutePolicy(repo.db, 7200, nil, time.Now())
	clock := &atomic.Int64{}
	clock.Store(time.Now().UnixNano())
	return enqueueAbsolute(t, repo, clock, "logs-audited", "", time.Time{}, 3)
}

func doRequeue(ctx context.Context, repo *TaskRepository, task *domain.Task) error {
	_, err := repo.RequeueDLQTask(ctx, task.ID)
	return err
}

func doDelete(ctx context.Context, repo *TaskRepository, task *domain.Task) error {
	return repo.DeleteTask(ctx, task.ID)
}

func doCancel(ctx context.Context, repo *TaskRepository, task *domain.Task) error {
	_, err := repo.CancelTask(ctx, cancelOf(task, cancelReason))
	return err
}

// openDurableDB opens a store that syncs every commit. A task with a deadline
// needs that.
func openDurableDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(Options{Path: t.TempDir(), FsyncOnCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestAnActionAndItsRecordAreOneCommit: the record comes with the action in one
// batch, so there is never one without the other. An action whose write failed
// has none, and what is stored says who did what.
func TestAnActionAndItsRecordAreOneCommit(t *testing.T) {
	for _, tc := range oneBatchActions() {
		t.Run(tc.name, func(t *testing.T) {
			db := openDurableDB(t)
			act := tc.prepare(t, db)
			commits := 0
			db.onWrite = func() { commits++ }
			ctx, entry := actAs(t, dlqTenant, tc.action)
			if err := act(ctx); err != nil || commits != 1 {
				t.Fatalf("%d commits, %v; want 1", commits, err)
			}
			records := wholeTrail(t, db)
			if len(records) != 1 {
				t.Fatalf("the trail has %d records, want 1: %+v", len(records), records)
			}
			got := records[0]
			detail := ""
			if got.Detail != nil {
				detail = asJSON(t, got.Detail)
			}
			if got.Action != tc.action || got.Outcome != audit.Succeeded || got.VersionBefore != tc.before || got.VersionAfter != tc.after || detail != tc.detail {
				t.Errorf("record %+v with detail %s; want versions %d and %d, detail %s", got, detail, tc.before, tc.after, tc.detail)
			}
			if got.TenantID != dlqTenant || got.Actor != "ops" || got.Target != "it" || got.RequestID != "req-1" || got.ID == "" {
				t.Errorf("record %+v does not say who did it", got)
			}
			// It was done, also for a client that left before the answer.
			if closed, verdict := entry.Close(audit.Answer{Cut: true}); verdict != audit.Settled || asJSON(t, closed) != asJSON(t, got) {
				t.Errorf("the entry closed with verdict %d as %+v; want nothing left to write for %+v", verdict, closed, got)
			}
		})
		t.Run(tc.name+", and the write fails", func(t *testing.T) {
			db := openDurableDB(t)
			act := tc.prepare(t, db)
			db.AttachReplicator(&failingReplicator{err: fmt.Errorf("replicate: %w", domain.ErrOutcomeUnknown), leadsAfter: true})
			ctx, entry := actAs(t, dlqTenant, tc.action)
			if err := act(ctx); domain.CodeOf(err) != domain.ErrOutcomeUnknown.Code {
				t.Fatalf("err %v, want an unknown outcome", err)
			}
			if records := wholeTrail(t, db); len(records) != 0 {
				t.Errorf("the trail says that a write that failed was done: %+v", records)
			}
			if closed, verdict := entry.Close(audit.Answer{Code: domain.ErrOutcomeUnknown.Code}); verdict != audit.Settled || closed.Outcome != audit.Unknown {
				t.Errorf("the entry closed with verdict %d as %+v; want an unknown outcome and nothing left to write", verdict, closed)
			}
		})
	}
}

// TestAnActionWithoutAnAdministratorHasNoRecord: the same stores also serve the
// runner of the schedules and calls that no request made.
func TestAnActionWithoutAnAdministratorHasNoRecord(t *testing.T) {
	for _, tc := range oneBatchActions() {
		db := openDurableDB(t)
		must(t, tc.prepare(t, db))
		if records := wholeTrail(t, db); len(records) != 0 {
			t.Errorf("%s: the trail has %+v", tc.name, records)
		}
	}
	db := openTestDB(t)
	store := NewScheduleStore(db)
	created, _, err := store.Upsert(t.Context(), mustSchedule(t, dlqTenant, "sync", schedule.Spec{}, testNow))
	if err != nil {
		t.Fatal(err)
	}
	step := schedule.Step{Version: created.Version, Slot: created.NextRunAt, TaskID: "t-1", Next: created.NextRunAt.Add(time.Hour)}
	if _, applied, err := store.Advance(t.Context(), created.ScheduleID, step); err != nil || !applied {
		t.Fatalf("advance: %v, %v", applied, err)
	}
	if records := wholeTrail(t, db); len(records) != 0 {
		t.Errorf("a slot that fired is in the trail: %+v", records)
	}
}

// TestTheHistoryOfARunDoesNotCarryItsRecord: a run by hand is the task that it
// created. Its entry in the history is another write, which can fail while the
// task is there, so the record is still to be written after it.
func TestTheHistoryOfARunDoesNotCarryItsRecord(t *testing.T) {
	db := openTestDB(t)
	must(t, putSchedule(t, db, schedule.Spec{}))
	ctx, entry := actAs(t, dlqTenant, audit.ScheduleRun)
	run := schedule.Run{FiredAt: testNow, TaskID: "t-1", Outcome: schedule.OutcomeManual}
	if err := NewScheduleStore(db).RecordRun(ctx, schedule.PhysicalID(dlqTenant, "sync"), run); err != nil {
		t.Fatal(err)
	}
	if records := wholeTrail(t, db); len(records) != 0 {
		t.Errorf("the history wrote the record: %+v", records)
	}
	if _, verdict := entry.Close(audit.Answer{}); verdict != audit.Owed {
		t.Errorf("verdict %d, want a record that is still to be written", verdict)
	}
}

// TestARepeatedWriteLeavesNoRecord: a controller puts what is there already
// and deletes what is gone, over and over. The trail holds only what changed.
func TestARepeatedWriteLeavesNoRecord(t *testing.T) {
	db := openTestDB(t)
	must(t, putTopic(t, db, 1))
	must(t, putSubscription(t, db, 1))
	must(t, putSchedule(t, db, schedule.Spec{}))
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	cancel := func(task *domain.Task) func(context.Context) error {
		return func(ctx context.Context) error { return doCancel(ctx, repo, task) }
	}
	asked, cancelled := aHeldTask(t, repo), aReadyTask(t, repo)
	must(t, cancel(asked))
	must(t, cancel(cancelled))
	outbox, given := aCallbackGivenUp(t, db)
	redeliver := func(ctx context.Context) error { return outbox.Redeliver(ctx, dlqTenant, given.ID) }
	must(t, redeliver)
	for name, act := range map[string]func(context.Context) error{
		"cancel a cancelled task":     cancel(cancelled),
		"ask again for a cancel":      cancel(asked),
		"redeliver what is pending":   redeliver,
		"put a topic again":           putTopic(t, db, 1),
		"put a subscription again":    putSubscription(t, db, 1),
		"put a schedule again":        putSchedule(t, db, schedule.Spec{}),
		"delete a topic that is gone": func(ctx context.Context) error { return NewTopicStore(db).Delete(ctx, dlqTenant, "gone") },
		"delete a schedule that is gone": func(ctx context.Context) error {
			return NewScheduleStore(db).Delete(ctx, dlqTenant, "gone")
		},
	} {
		ctx, entry := actAs(t, dlqTenant, audit.TopicUpsert)
		if err := act(ctx); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, verdict := entry.Close(audit.Answer{}); verdict != audit.Silent {
			t.Errorf("%s: verdict %d, want nothing to tell", name, verdict)
		}
	}
	if records := wholeTrail(t, db); len(records) != 0 {
		t.Errorf("the trail has %+v", records)
	}
}

// A refusal says in which queue the task is, as far as the store has seen it.
func TestARefusedTaskActionNamesItsQueue(t *testing.T) {
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	waiting := enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
	refused := func(action audit.Action, act func(context.Context) error, want *domain.Error) audit.Record {
		t.Helper()
		ctx, entry := actAs(t, dlqTenant, action)
		if err := act(ctx); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", action, err, want)
		}
		record, verdict := entry.Close(audit.Answer{Code: want.Code})
		if verdict != audit.Owed || record.Outcome != audit.Refused {
			t.Fatalf("%s: verdict %d for %+v, want a refusal to write", action, verdict, record)
		}
		return record
	}
	requeue := refused(audit.TaskRequeue, func(ctx context.Context) error { _, err := repo.RequeueDLQTask(ctx, waiting.ID); return err }, domain.ErrTaskNotInDLQ)
	if _, ok := claimOne(t, repo); !ok {
		t.Fatal("no task to claim")
	}
	remove := refused(audit.TaskDelete, func(ctx context.Context) error { return repo.DeleteTask(ctx, waiting.ID) }, domain.ErrTaskInProgress)
	for _, record := range []audit.Record{requeue, remove} {
		if got := asJSON(t, record.Detail); got != `{"command":"GENERATE_MASTER"}` {
			t.Errorf("%s: detail %s", record.Action, got)
		}
	}
	failed := aDeadLetter(t, repo)
	cancel := refused(audit.TaskCancel, func(ctx context.Context) error { return doCancel(ctx, repo, failed) }, domain.ErrTaskAlreadyFinished)
	if got := asJSON(t, cancel.Detail); got != `{"status":"FAILED"}` {
		t.Errorf("the cancel of a task that has failed has the detail %s", got)
	}
	gone := refused(audit.TaskDelete, func(ctx context.Context) error { return repo.DeleteTask(ctx, "no-such-task") }, domain.ErrTaskNotFound)
	if gone.Detail != nil {
		t.Errorf("a task that does not exist has the detail %v", gone.Detail)
	}
}

// lastingReplicator applies the first writes and fails the later ones.
type lastingReplicator struct {
	switchReplicator
	writes int
	err    error
}

func (r *lastingReplicator) Replicate(repr []byte) error {
	if r.writes == 0 {
		return r.err
	}
	r.writes--
	return r.switchReplicator.Replicate(repr)
}

// TestABulkActionCountsWhatItCommitted: a bulk action takes several commits,
// and the client of one that failed on the way learns no number. The record
// has it.
func TestABulkActionCountsWhatItCommitted(t *testing.T) {
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	results := NewResultRepository(db, time.UTC)
	for range dlqRequeueChunk + 10 {
		deadLetter(t, repo, "bulk", dlqTenant, 0)
	}
	for i := range cleanupChunk + 10 {
		finishTask(t, repo, results, "done-"+strconv.Itoa(i), scopeTenantB, domain.StatusCompleted)
	}
	requeue := func(ctx context.Context) error {
		_, err := repo.RequeueDLQ(ctx, "bulk", dlqTenant, 1000)
		return err
	}
	// It purges what the requeues made ready.
	purge := func(ctx context.Context) error {
		_, err := repo.PurgeQueue(ctx, "bulk", dlqTenant, domain.QueueStateReady, 1000)
		return err
	}
	cleanup := func(ctx context.Context) error {
		_, err := repo.CleanupFinished(ctx, scopeTenantB, 1000, allDue())
		return err
	}
	for _, tc := range []struct {
		name   string
		act    func(context.Context) error
		failAt error
		answer audit.Answer
		want   audit.Outcome
		detail string
	}{
		{"requeue, the second commit is refused", requeue, domain.ErrLeaderUnavailable, audit.Answer{Code: "leader_unavailable"}, audit.Partial, `{"requeued":64}`},
		{"requeue the rest", requeue, nil, audit.Answer{}, audit.Succeeded, `{"requeued":10}`},
		{"requeue from an empty queue", requeue, nil, audit.Answer{}, "", ""},
		{"purge, and the client leaves after a commit", purge, domain.ErrLeaderUnavailable, audit.Answer{Cut: true}, audit.Partial, `{"purged":64}`},
		{"purge the rest", purge, nil, audit.Answer{}, audit.Succeeded, `{"purged":10}`},
		{"purge an empty queue", purge, nil, audit.Answer{}, "", ""},
		{"cleanup, the second commit has no known outcome", cleanup, domain.ErrOutcomeUnknown, audit.Answer{Code: "outcome_unknown"}, audit.Unknown, `{"deleted":256}`},
		{"clean up the rest", cleanup, nil, audit.Answer{}, audit.Succeeded, `{"deleted":10}`},
		{"clean up nothing", cleanup, nil, audit.Answer{}, "", ""},
	} {
		repl := &lastingReplicator{writes: math.MaxInt, err: tc.failAt}
		repl.db = db.Raw()
		if tc.failAt != nil {
			repl.writes = 1
		}
		db.AttachReplicator(repl)
		ctx, entry := actAs(t, dlqTenant, audit.DLQRequeue)
		if err := tc.act(ctx); !errors.Is(err, tc.failAt) {
			t.Fatalf("%s: %v, want %v", tc.name, err, tc.failAt)
		}
		record, verdict := entry.Close(tc.answer)
		if tc.want == "" {
			if verdict != audit.Silent {
				t.Errorf("%s: closed as %+v, want nothing to tell", tc.name, record)
			}
			continue
		}
		if verdict != audit.Owed || record.Outcome != tc.want || asJSON(t, record.Detail) != tc.detail {
			t.Errorf("%s: verdict %d for %+v; want %s with %s", tc.name, verdict, record, tc.want, tc.detail)
		}
	}
	if records := wholeTrail(t, db); len(records) != 0 {
		t.Errorf("a bulk action put a record in one of its commits: %+v", records)
	}
}

// TestADeletionThatPurgesIsMoreThanItsLastCommit: tasks go before their
// subscription does. A record in the last batch would be lost with it, and nobody
// would know who deleted them.
func TestADeletionThatPurgesIsMoreThanItsLastCommit(t *testing.T) {
	db := openTestDB(t)
	must(t, putSubscription(t, db, 1))
	repo, act := NewTaskRepository(db, time.UTC, "fixed", 1, 5), deleteSubscription(db, 100)
	repl := &lastingReplicator{}
	repl.db = db.Raw()
	db.AttachReplicator(repl)
	for _, tc := range []struct {
		name  string
		fault error
		want  audit.Outcome
	}{
		{"the last commit has no known outcome", domain.ErrOutcomeUnknown, audit.Unknown},
		{"the lead is lost before the last commit", domain.ErrLeaderUnavailable, audit.Partial},
		{"the last commit goes through", nil, audit.Succeeded},
	} {
		repl.writes, repl.err = math.MaxInt, tc.fault
		deadLetter(t, repo, "events:billing", dlqTenant, 0)
		answer := audit.Answer{}
		if tc.fault != nil {
			repl.writes, answer.Code = 1, domain.CodeOf(tc.fault)
		}
		ctx, entry := actAs(t, dlqTenant, audit.SubscriptionDelete)
		if err := act(ctx); !errors.Is(err, tc.fault) {
			t.Fatalf("%s: %v, want %v", tc.name, err, tc.fault)
		}
		record, verdict := entry.Close(answer)
		if verdict != audit.Owed || record.Outcome != tc.want || record.VersionBefore != 1 || asJSON(t, record.Detail) != `{"purged":1}` {
			t.Errorf("%s: verdict %d for %+v; want %s that is still to be written, with one purged task", tc.name, verdict, record, tc.want)
		}
	}
	if records := wholeTrail(t, db); len(records) != 0 {
		t.Errorf("a record is in the last batch: %+v", records)
	}
}

// TestACleanupCountsBothItsIndexes: a task that finished before policies were
// enforced goes by the time index, and a later one by the finished index. Each
// index has commits of its own, and the record counts them together.
func TestACleanupCountsBothItsIndexes(t *testing.T) {
	f := newPolicyFixture(t)
	f.db.SetFinishedIndex(func() error { return domain.ErrFeatureUnavailable })
	f.finishNew(t, "before", domain.StatusCompleted, 0)
	f.db.SetFinishedIndex(func() error { return nil })
	plantFinished(t, f.db, "after", countTenant, time.Now(), 3*retentionChunk)
	allOver := time.Now().Add(2 * queuetopic.DefaultDLQRetentionSeconds * time.Second)

	repl := &lastingReplicator{writes: 2, err: domain.ErrLeaderUnavailable}
	repl.db = f.db.Raw()
	f.db.AttachReplicator(repl)
	for _, tc := range []struct {
		err     error
		answer  audit.Answer
		outcome audit.Outcome
		deleted int
	}{
		{domain.ErrLeaderUnavailable, audit.Answer{Code: domain.ErrLeaderUnavailable.Code}, audit.Partial, 1 + retentionChunk},
		{nil, audit.Answer{}, audit.Succeeded, 2 * retentionChunk},
	} {
		ctx, entry := actAs(t, countTenant, audit.TaskCleanup)
		if _, err := f.repo.CleanupFinished(ctx, countTenant, 10*retentionChunk, allOver); !errors.Is(err, tc.err) {
			t.Fatalf("cleanup: %v, want %v", err, tc.err)
		}
		record, verdict := entry.Close(tc.answer)
		if verdict != audit.Owed || record.Outcome != tc.outcome || record.Detail[audit.DetailDeleted] != tc.deleted {
			t.Errorf("verdict %d for %+v; want %s with %d deleted tasks", verdict, record, tc.outcome, tc.deleted)
		}
		repl.writes = math.MaxInt
	}
}

// The commits of every shard count as one action.
func TestABulkActionCountsEveryShard(t *testing.T) {
	sharded, shards := newShardedDLQRepo(t, 2)
	perShard := map[int]int{}
	for perShard[0] == 0 || perShard[1] == 0 {
		task := deadLetter(t, sharded, dlqCmd, dlqTenant, 0)
		perShard[sharded.shardOf(task.ID)]++
	}
	var record audit.Record
	for _, tc := range []struct {
		count string
		act   func(context.Context) error
	}{
		{"requeued", func(ctx context.Context) error {
			_, err := sharded.RequeueDLQ(ctx, dlqCmd, dlqTenant, 1000)
			return err
		}},
		// The requeued tasks are ready.
		{"purged", func(ctx context.Context) error {
			_, err := sharded.PurgeQueue(ctx, dlqCmd, dlqTenant, domain.QueueStateReady, 1000)
			return err
		}},
	} {
		ctx, entry := actAs(t, dlqTenant, audit.DLQRequeue)
		if err := tc.act(ctx); err != nil {
			t.Fatal(err)
		}
		record, _ = entry.Close(audit.Answer{})
		if want := fmt.Sprintf(`{"%s":%d}`, tc.count, perShard[0]+perShard[1]); asJSON(t, record.Detail) != want {
			t.Fatalf("detail %s, want %s", asJSON(t, record.Detail), want)
		}
	}
	// The wrapper keeps the record in the first shard that this node leads.
	shards[0].db.AttachReplicator(followerReplicator{})
	if err := NewAuditStore(shards[0].db, shards[1].db).Append(record); err != nil {
		t.Fatal(err)
	}
	if got := wholeTrail(t, shards[1].db); len(got) != 1 || got[0].ID != record.ID {
		t.Fatalf("the shard that is led here has %+v", got)
	}
	shards[1].db.AttachReplicator(followerReplicator{})
	if err := NewAuditStore(shards[0].db, shards[1].db).Append(record); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("append on a node that leads no shard: %v, want a not-leader error", err)
	}
}

// How an announced action ended goes over its record, wherever that is. Another
// shard must not take it when this node does not lead that one any more: the trail
// would have two records of one action, and they contradict each other.
func TestAppendReplacesTheRecordOfAnAnnouncedAction(t *testing.T) {
	first, second := openTestDB(t), openTestDB(t)
	record := audit.Record{ID: "r", TenantID: "acme", At: testNow, Action: audit.ClusterBackup, Outcome: audit.Unknown}
	if err := NewAuditStore(second).Append(record); err != nil {
		t.Fatal(err)
	}
	both := NewAuditStore(first, second)
	record.Outcome = audit.Partial
	if err := both.Append(record); err != nil {
		t.Fatal(err)
	}
	if got := wholeTrail(t, first, second); len(got) != 1 || got[0].Outcome != audit.Partial {
		t.Fatalf("the trail has %+v, want one record with the outcome partial", got)
	}
	second.AttachReplicator(followerReplicator{})
	record.Outcome = audit.Succeeded
	if err := both.Append(record); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("append for a shard that another node leads: %v, want a not-leader error", err)
	}
	if got := wholeTrail(t, first, second); len(got) != 1 || got[0].Outcome != audit.Partial {
		t.Fatalf("the trail has %+v after an append that failed", got)
	}
}

func TestAppendKeepsTheReasonOfAFailure(t *testing.T) {
	db := openTestDB(t)
	db.AttachReplicator(&failingReplicator{err: fmt.Errorf("replicate: %w", domain.ErrOutcomeUnknown), leadsAfter: true})
	if err := NewAuditStore(db).Append(audit.Record{ID: "r", At: testNow}); domain.CodeOf(err) != domain.ErrOutcomeUnknown.Code {
		t.Fatalf("append: %v, want an unknown outcome", err)
	}
	// JSON has no year of five digits.
	if err := NewAuditStore(db).Append(audit.Record{ID: "r", At: time.Date(10_000, 1, 1, 0, 0, 0, 0, time.UTC)}); err == nil {
		t.Fatal("a record that JSON cannot hold was appended")
	}
}

// ---------- reading ----------

// auditFixture stores random records of a few tenants in two shards and
// returns them, the newest first. Many of them have the same time.
func auditFixture(t *testing.T, n int) (*AuditStore, []audit.Record) {
	t.Helper()
	shards := []*DB{openTestDB(t), openTestDB(t)}
	random := rand.New(rand.NewPCG(790, uint64(n)))
	tenants := []string{"acme", "acme-2", "acm", ""}
	actors, targets := []string{"jane", "Jane", "ops"}, []string{"SEND_INVOICE", "billing", ""}
	records := make([]audit.Record, n)
	for i := range records {
		records[i] = audit.Record{
			ID: fmt.Sprintf("%08x-%d", random.Uint32(), i), At: testNow.Add(time.Duration(random.IntN(n/2)) * time.Second),
			TenantID: tenants[random.IntN(len(tenants))], Actor: actors[random.IntN(len(actors))], Action: audit.Actions()[random.IntN(3)],
			Target: targets[random.IntN(len(targets))], Outcome: audit.Succeeded, Detail: map[string]any{"n": float64(i)},
		}
		if err := NewAuditStore(shards[random.IntN(2)]).Append(records[i]); err != nil {
			t.Fatal(err)
		}
	}
	slices.SortFunc(records, func(a, b audit.Record) int {
		return cmp.Or(b.At.Compare(a.At), strings.Compare(b.ID, a.ID))
	})
	return NewAuditStore(shards...), records
}

// TestListReadsTheTrailInPages compares every page with a plain filter over all
// records: nothing is lost or given twice between the pages, the shards and the
// tenants, also among records of the same nanosecond.
func TestListReadsTheTrailInPages(t *testing.T) {
	store, all := auditFixture(t, 300)
	since, until := testNow.Add(40*time.Second), testNow.Add(110*time.Second)
	for name, query := range map[string]audit.Query{
		"a tenant":                    {TenantID: "acme"},
		"a tenant whose name goes on": {TenantID: "acme-2"},
		"a tenant whose name ends":    {TenantID: "acm"},
		"the tasks without a tenant":  {TenantID: ""},
		"a tenant without records":    {TenantID: "nobody"},
		"every tenant":                {AllTenants: true},
		"since":                       {TenantID: "acme", Since: since},
		"until":                       {TenantID: "acme", Until: until},
		"a span of every tenant":      {AllTenants: true, Since: since, Until: until},
		"an empty span":               {AllTenants: true, Since: until, Until: since},
		"an action":                   {TenantID: "acme", Action: audit.TopicDelete},
		"an actor":                    {TenantID: "acme", Actor: "jane"},
		"a target in another case":    {AllTenants: true, Target: "send_invoice"},
		"everything at once":          {TenantID: "acme", Since: since, Until: until, Action: audit.TopicUpsert, Actor: "ops", Target: "billing"},
		"an action that never was":    {AllTenants: true, Action: audit.TaskDelete},
	} {
		var want []string
		for _, r := range all {
			switch {
			case !query.AllTenants && r.TenantID != query.TenantID,
				!query.Since.IsZero() && r.At.Before(query.Since),
				!query.Until.IsZero() && !r.At.Before(query.Until),
				query.Action != "" && r.Action != query.Action,
				query.Actor != "" && r.Actor != query.Actor,
				query.Target != "" && !strings.EqualFold(r.Target, query.Target):
				continue
			}
			want = append(want, asJSON(t, r))
		}
		for _, limit := range []int{1, 7, 500} {
			query.Limit, query.Cursor = limit, ""
			var got []string
			for pages := 0; ; pages++ {
				page, err := store.List(t.Context(), query)
				if err != nil || len(page.Records) > limit || pages > len(all) {
					t.Fatalf("%s, limit %d: page %d has %d records, %v", name, limit, pages, len(page.Records), err)
				}
				for _, r := range page.Records {
					got = append(got, asJSON(t, r))
				}
				if query.Cursor = page.NextCursor; query.Cursor == "" {
					break
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s, limit %d: read %d records, want %d in this order", name, limit, len(got), len(want))
			}
		}
	}
}

// TestACursorDoesNotLeaveTheTenant: a cursor is a time and an ID. One that an
// operator or another tenant got only moves the caller within its own trail.
func TestACursorDoesNotLeaveTheTenant(t *testing.T) {
	store, all := auditFixture(t, 60)
	everything, err := store.List(t.Context(), audit.Query{AllTenants: true, Limit: 5})
	if err != nil || everything.NextCursor == "" {
		t.Fatalf("first page of everything: %v", err)
	}
	high := base64.RawURLEncoding.EncodeToString([]byte("\xff\xff\xff\xff\xff\xff\xff\xff/\xff"))
	low := base64.RawURLEncoding.EncodeToString([]byte("\x00\x00\x00\x00\x00\x00\x00\x00/\x00"))
	for _, cursor := range []string{everything.NextCursor, high, low} {
		page, err := store.List(t.Context(), audit.Query{TenantID: "acme", Limit: 500, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Records {
			if r.TenantID != "acme" {
				t.Fatalf("tenant acme read %+v", r)
			}
		}
		if own := slices.IndexFunc(all, func(r audit.Record) bool { return r.TenantID == "acme" }); cursor == high && page.Records[0].ID != all[own].ID {
			t.Fatalf("the first record is %+v, want the newest one of the tenant", page.Records[0])
		}
	}
	for _, cursor := range []string{"!", "AA", base64.RawURLEncoding.EncodeToString([]byte("12345678/")), base64.RawURLEncoding.EncodeToString([]byte("12345678-id"))} {
		if _, err := store.List(t.Context(), audit.Query{TenantID: "acme", Limit: 5, Cursor: cursor}); !errors.Is(err, domain.ErrInvalidRequest) {
			t.Errorf("cursor %q: %v, want invalid_request", cursor, err)
		}
	}
}

// TestAFilterThatSelectsNothingEndsItsPage: no index knows the action, so a
// filtered page stops after a bounded number of records and has a cursor.
func TestAFilterThatSelectsNothingEndsItsPage(t *testing.T) {
	db := openTestDB(t)
	b := db.Batch()
	const total = maxFilteredReads + 100
	for i := range total {
		record := audit.Record{ID: strconv.Itoa(i), At: testNow.Add(time.Duration(i)), TenantID: "acme", Action: audit.TopicUpsert}
		if i == 50 {
			record.Action = audit.TopicDelete
		}
		if err := b.Set(auditKey(record), []byte(asJSON(t, record)), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CommitBatch(b); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	query := audit.Query{TenantID: "acme", Action: audit.TopicDelete, Limit: 10}
	first, err := NewAuditStore(db).List(t.Context(), query)
	if err != nil || len(first.Records) != 0 || first.NextCursor == "" {
		t.Fatalf("first page: %d records, cursor %q, %v; want none and a cursor", len(first.Records), first.NextCursor, err)
	}
	query.Cursor = first.NextCursor
	second, err := NewAuditStore(db).List(t.Context(), query)
	if err != nil || len(second.Records) != 1 || second.Records[0].ID != "50" || second.NextCursor != "" {
		t.Fatalf("second page: %+v, %v; want the one record and the end", second, err)
	}
}

func TestListFailsForADamagedRecord(t *testing.T) {
	db := openTestDB(t)
	if err := db.Set(auditKey(audit.Record{ID: "r", At: testNow, TenantID: "acme"}), []byte("{")); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAuditStore(db).List(t.Context(), audit.Query{TenantID: "acme", Limit: 5}); err == nil || !strings.Contains(err.Error(), "decode audit record") {
		t.Fatalf("err %v, want one that names the record", err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewAuditStore(db).List(gone, audit.Query{TenantID: "acme", Limit: 5}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v for a client that left", err)
	}
}

func TestAuditTimesSort(t *testing.T) {
	times := []time.Time{
		{}, time.Unix(0, 0), time.Unix(0, 1), testNow, testNow.Add(1), time.Unix(0, math.MaxInt64), time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	var keys []string
	for _, at := range times {
		keys = append(keys, string(auditTime(at)))
	}
	if !slices.IsSorted(keys) || keys[0] != keys[1] || keys[5] != keys[6] {
		t.Fatalf("times are encoded as %x", keys)
	}
	if keys[3] == keys[4] {
		t.Fatal("two nanoseconds have one key")
	}
}
