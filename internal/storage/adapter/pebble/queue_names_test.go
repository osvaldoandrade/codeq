package pebble

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The words queue keys use for their states. A command and a tenant may be
// called like one, and every key has to be read back to what it was written
// for all the same.
var stateWords = []string{"pending", "delayed", "inprog", "dlq", "done"}

// awkwardTenants are the tenants of these tests. Two of them have the length
// that lets a tenant and a state fill the eight bytes of a sequence.
func awkwardTenants() []string { return append([]string{"", "ab", "acme"}, stateWords...) }

// awkwardCommands are all commands of one to three segments out of the state
// words and a plain one, and some of four, whose third segment lies where the
// state of a shorter command does. Those with a slash can only be old ones.
func awkwardCommands() []domain.Command {
	words := append([]string{"a"}, stateWords...)
	var out []domain.Command
	last := []string{""}
	for range 3 {
		var next []string
		for _, start := range last {
			for _, word := range words {
				next = append(next, start+word+"/")
				out = append(out, domain.Command(start+word))
			}
		}
		last = next
	}
	for _, word := range stateWords {
		out = append(out, domain.Command("a/ab/"+word+"/c"), domain.Command("a/ab/"+word+"/"+word))
	}
	return out
}

// written is what a queue key is written for, as a value that compares.
type written struct {
	command, tenant string
	state           domain.QueueState
	priority        int
	order           uint64
	id              string
}

func readAs(e queuekey.Entry) written {
	return written{string(e.Command), string(e.Tenant), e.State, e.Priority, e.Order, string(e.ID)}
}

// TestEveryKeyIsReadBackToWhatItWasWrittenFor: whatever the command and the
// tenant are called, and whatever the raw bytes of a sequence or a score spell.
func TestEveryKeyIsReadBackToWhatItWasWrittenFor(t *testing.T) {
	t.Parallel()
	spells := func(text string) uint64 { return binary.BigEndian.Uint64([]byte(text)) }
	sequences := []uint64{0, 1, '/', spells("\x00\x00\x00\x00/dlq"), spells("////////"), spells("acme/dlq"), spells("a/ab/dlq"), spells("_/inprog"), math.MaxUint64}
	scores := []uint64{0, uint64(time.Now().Unix()), spells("\x00\x00\x00\x00/dlq"), spells("\x00\x00\x00\x01/dlq"), 253402300799} // the last second of the year 9999
	noScores := []uint64{1 << 40, spells("acme/dlq"), spells("a/ab/dlq"), spells("_/inprog"), math.MaxUint64}
	// A command from before the rule for names may hold the byte of a priority.
	raw := []domain.Command{"/", "a/", "/a", "a//b", "GENERATE_Master", "a/b/pending/\t", "a/b/pending/\t/c", "a/b/delayed/\x00\x00\x00", "a/b/done/\x00\x00\x00"}

	for i, cmd := range append(raw, awkwardCommands()...) {
		for _, tenant := range awkwardTenants() {
			body, err := json.Marshal(domain.Task{Command: cmd, TenantID: tenant})
			if err != nil {
				t.Fatal(err)
			}
			withBody := func([]byte) ([]byte, error) { return body, nil }
			gone := func([]byte) ([]byte, error) { return nil, ErrNotFound }
			// check reads key with the body of its task and, unless unsure,
			// without it.
			check := func(key []byte, want written, unsure bool) {
				t.Helper()
				want.command, want.tenant = cmdSeg(cmd), tenant
				for name, get := range map[string]func([]byte) ([]byte, error){"with": withBody, "without": gone} {
					if name == "without" && unsure {
						continue
					}
					if got, ok := queuekey.Read(key, get); !ok || readAs(got) != want {
						t.Fatalf("%q read %s a body: %+v ok=%v, want %+v", key, name, readAs(got), ok, want)
					}
				}
			}
			for _, id := range []string{"t1", "dlq", "5f0c1a4e-0000-4000-8000-000000000001"} {
				unsure := i < len(raw) && strings.ContainsAny(string(cmd), "\t\x00")
				for _, n := range sequences {
					for _, prio := range []int{coretask.MinPriority, coretask.MaxPriority} {
						check(KeyPending(cmd, tenant, prio, n, id), written{state: domain.QueueStateReady, priority: prio, order: n, id: id}, unsure)
					}
				}
				for _, n := range scores {
					check(KeyDelayed(cmd, tenant, n, id), written{state: domain.QueueStateDelayed, order: n, id: id}, unsure)
					check(KeyDone(cmd, tenant, n, id), written{state: queuekey.Finished, order: n, id: id}, unsure)
				}
				for _, n := range noScores {
					check(KeyDelayed(cmd, tenant, n, id), written{state: domain.QueueStateDelayed, order: n, id: id}, true)
				}
				check(KeyInprog(cmd, tenant, id), written{state: domain.QueueStateInProgress, id: id}, unsure)
				check(KeyDLQ(cmd, tenant, id), written{state: domain.QueueStateDLQ, id: id}, unsure)
			}
		}
	}
}

// queueFixture is one queue with one task in each state.
type queueFixture struct {
	cmd                          domain.Command
	tenant                       string
	ready, later, leased, failed string
}

func fillQueue(t *testing.T, repo *TaskRepository, cmd domain.Command, tenant string) queueFixture {
	t.Helper()
	ctx := context.Background()
	create := func(visibleAt time.Time) string {
		t.Helper()
		task, err := repo.Enqueue(ctx, cmd, `{}`, 3, "", 1, "", "", "", visibleAt, tenant)
		if err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	claim := func(want string) {
		t.Helper()
		got, ok, err := repo.Claim(ctx, scopeWorker, []domain.Command{cmd}, 600, 50, 1, tenant)
		if err != nil || !ok || got.ID != want {
			t.Fatalf("claim of %q of %q: %+v ok=%v err=%v, want %s", cmd, tenant, got, ok, err, want)
		}
	}
	q := queueFixture{cmd: cmd, tenant: tenant, failed: create(time.Time{})}
	claim(q.failed)
	returned, err := repo.Nack(ctx, q.failed, scopeWorker, tenant, coretask.Nack{Reason: "boom"}, coretask.Limits{MaxAttempts: 1})
	if err != nil || !returned.DeadLettered {
		t.Fatalf("nack: %+v err=%v", returned, err)
	}
	q.leased = create(time.Time{})
	claim(q.leased)
	q.ready, q.later = create(time.Time{}), create(time.Now().Add(time.Hour))
	return q
}

// oneInEach are the counters of a queue as fillQueue leaves it.
func oneInEach(cmd domain.Command) domain.QueueStats {
	return domain.QueueStats{
		Command: cmd, Ready: 1, Delayed: 1, InProgress: 1, DLQ: 1, ReadyByPriority: []domain.PriorityCount{{Priority: 3, Count: 1}},
		DispatchStats: &domain.DispatchStats{InFlight: 1},
	}
}

// expectFound holds a repository that has just read the index to one ready
// task, one delayed task and one lease of q.
func (q queueFixture) expectFound(t *testing.T, repo *TaskRepository, when string) {
	t.Helper()
	if _, held := repo.db.Leases.Get(q.leased); !held {
		t.Errorf("%q of %q, %s: the lease was not found", q.cmd, q.tenant, when)
	}
	if n := delayedIn(repo, q.cmd, q.tenant); n != 1 {
		t.Errorf("%q of %q, %s: %d delayed tasks found, want 1", q.cmd, q.tenant, when, n)
	}
	if hint, ok := repo.popHint(context.Background(), q.cmd, q.tenant, 3); !ok || hint.id != q.ready {
		t.Errorf("%q of %q, %s: ready task %+v ok=%v, want %s", q.cmd, q.tenant, when, hint, ok, q.ready)
	}
}

// awkwardStore is a store with a queue of every awkward name for every awkward
// tenant. Many of their keys lie below the prefix of another queue. The failed
// task of each queue is among its finished ones, too.
func awkwardStore(t *testing.T) (*DB, *TaskRepository, []queueFixture) {
	t.Helper()
	db := openTestDB(t)
	keepFinished(db)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	var queues []queueFixture
	for _, cmd := range awkwardCommands() {
		for _, tenant := range awkwardTenants() {
			queues = append(queues, fillQueue(t, repo, cmd, tenant))
		}
	}
	return db, repo, queues
}

// TestQueuesAreFoundAgainWhateverTheirNames: the ready tasks, the delayed ones
// and the leases of every queue are found again when a server starts and when
// it becomes the leader, and the sequence goes on where it was.
func TestQueuesAreFoundAgainWhateverTheirNames(t *testing.T) {
	t.Parallel()
	db, _, queues := awkwardStore(t)
	last := db.seq.Load()
	if err := db.recoverSeq(); err != nil || db.seq.Load() != last {
		t.Errorf("the sequence goes on after %d (%v), want %d", db.seq.Load(), err, last)
	}

	db.Leases.Clear()
	started := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	elected := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	elected.dispatchMu.Lock()
	err := elected.rebuildLocked()
	elected.dispatchMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	claiming := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	for _, q := range queues {
		q.expectFound(t, started, "after a start")
		q.expectFound(t, elected, "after an election")
		got, ok, err := claiming.Claim(context.Background(), scopeWorker, []domain.Command{q.cmd}, 600, 50, 1, q.tenant)
		if err != nil || !ok || got.ID != q.ready {
			t.Errorf("claim of %q of %q: %+v ok=%v err=%v, want %s", q.cmd, q.tenant, got, ok, err, q.ready)
		}
	}
}

// TestAWaitingClaimIsWokenPastOtherQueues: the name of an old command may hold
// any character, so entries of another queue can sort before the first delayed
// task of a queue.
func TestAWaitingClaimIsWokenPastOtherQueues(t *testing.T) {
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	const due = 1700000000
	other, own := KeyPending("jobs/eu/delayed/\x00\x00\x00\x00\x00", "acme", 0, 1, "a1"), KeyDelayed("jobs", "eu", due, "t1")
	if string(other) > string(own) {
		t.Fatal("the entry of the other queue has to come first")
	}
	if err := db.Set(other, nil); err != nil {
		t.Fatal(err)
	}
	if at, ok := repo.readEarliestDelayed(refOf("jobs", "eu")); ok {
		t.Errorf("woken at %v for the task of another queue", at)
	}
	if err := db.Set(own, nil); err != nil {
		t.Fatal(err)
	}
	if at, ok := repo.readEarliestDelayed(refOf("jobs", "eu")); !ok || at.Unix() != due {
		t.Errorf("woken at %v (%v), want %v", at, ok, time.Unix(due, 0))
	}
}

// TestAQueueTouchesOnlyItsOwnEntries: what is done to one queue neither counts
// nor shows nor removes an entry of a queue whose keys lie below its prefix.
func TestAQueueTouchesOnlyItsOwnEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, repo, queues := awkwardStore(t)
	expectAll := func(when string) {
		t.Helper()
		for _, q := range queues {
			stats, err := repo.QueueStats(ctx, q.cmd, q.tenant)
			if err != nil {
				t.Fatalf("%s: counters of %q of %q: %v", when, q.cmd, q.tenant, err)
			}
			if !reflect.DeepEqual(*stats, oneInEach(q.cmd)) {
				t.Fatalf("%s: counters of %q of %q: %+v, %+v; want one task in each state", when, q.cmd, q.tenant, stats, stats.DispatchStats)
			}
			for state, id := range map[domain.QueueState]string{
				domain.QueueStateReady: q.ready, domain.QueueStateDelayed: q.later, domain.QueueStateInProgress: q.leased, domain.QueueStateDLQ: q.failed,
				domain.QueueStateFailed: q.failed,
			} {
				page, err := repo.ListTasks(ctx, q.cmd, q.tenant, state, nil, 1, "")
				if err != nil || len(page.Tasks) != 1 || page.Tasks[0].ID != id || page.NextCursor != "" {
					t.Fatalf("%s: listing of %s of %q of %q: %+v, %v; want %s alone", when, state, q.cmd, q.tenant, page, err, id)
				}
			}
			if due, ok := repo.readEarliestDelayed(refOf(q.cmd, q.tenant)); !ok || time.Until(due) > time.Hour || time.Until(due) < 50*time.Minute {
				t.Fatalf("%s: the first delayed task of %q of %q is due at %v ok=%v, want in an hour", when, q.cmd, q.tenant, due, ok)
			}
		}
	}
	expectAll("filled")

	// The repair of leases and the requeue of dead letters remove an index
	// entry whose task is not what they expect there.
	for _, q := range queues {
		if n, err := repo.requeueExpired(ctx, q.cmd, 50, 5, q.tenant); err != nil || n != 0 {
			t.Fatalf("repair of the leases of %q of %q: %d, %v; want nothing to repair", q.cmd, q.tenant, n, err)
		}
	}
	expectAll("after the repair of leases")
	for i, q := range queues {
		got, err := repo.RequeueDLQ(ctx, q.cmd, q.tenant, 10)
		if err != nil || got.Requeued != 1 || got.Remaining {
			t.Fatalf("requeue of %q of %q: %+v, %v; want its one dead letter", q.cmd, q.tenant, got, err)
		}
		// Bring the queue back to one task in each state.
		requeued, ok, err := repo.Claim(ctx, scopeWorker, []domain.Command{q.cmd}, 600, 50, 1, q.tenant)
		if err != nil || !ok {
			t.Fatalf("claim of %q of %q: ok=%v err=%v", q.cmd, q.tenant, ok, err)
		}
		if _, err := repo.Nack(ctx, requeued.ID, scopeWorker, q.tenant, coretask.Nack{NotRetryable: true}, coretask.Limits{MaxAttempts: 1}); err != nil {
			t.Fatal(err)
		}
		// The ready task was first in line, so the two have changed places.
		queues[i].failed, queues[i].ready = requeued.ID, q.failed
	}
	expectAll("after the requeue of dead letters")
}

// TestQueueListShowsEveryQueueOfATenant: the list of a tenant has its queues
// under every name, and nothing of another tenant.
func TestQueueListShowsEveryQueueOfATenant(t *testing.T) {
	t.Parallel()
	_, repo, queues := awkwardStore(t)
	want, all := map[string]map[string]int64{}, map[string]int64{}
	for _, q := range queues {
		label := "codeq:q:" + string(q.cmd)
		if q.tenant != "" {
			label += ":" + q.tenant
		}
		if want[q.tenant] == nil {
			want[q.tenant] = map[string]int64{}
		}
		for _, state := range []string{":pending:3", ":delayed", ":inprog", ":dlq"} {
			want[q.tenant][label+state] = 1
			all[label+state]++
		}
	}
	for tenant, queues := range want {
		if got := queueCounts(t, repo, tenant); !maps.Equal(got, queues) {
			t.Errorf("%q has %d counts, want %d", tenant, len(got), len(queues))
			for label := range queues {
				if got[label] != 1 {
					t.Errorf("  %s is %d, want 1", label, got[label])
				}
			}
			for label := range got {
				if queues[label] == 0 {
					t.Errorf("  %s is of another tenant", label)
				}
			}
		}
	}
	if got := allQueueCounts(t, repo); !maps.Equal(got, all) {
		t.Errorf("across tenants: %d counts, want %d", len(got), len(all))
	}
}

// TestQueueListFindsOldCommandsInACrowd: the entries of an old command are
// found among the many of a queue whose prefix they lie below, and none of
// those are counted for the wrong tenant.
func TestQueueListFindsOldCommandsInACrowd(t *testing.T) {
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	set := func(key []byte) {
		t.Helper()
		if err := db.Set(key, nil); err != nil {
			t.Fatal(err)
		}
	}
	const crowd = 300
	for i := range crowd {
		id := fmt.Sprintf("t%04d", i)
		set(KeyDLQ("jobs", "eu", id))
		set(KeyInprog("jobs", "eu", id))
		set(KeyDelayed("jobs", "eu", uint64(i), id))
		set(KeyPending("jobs", "eu", i%10, uint64(i), id))
	}
	// Scores that are no time lie among and behind the names of old commands.
	// No release writes them, and still the walk has to get past them.
	for i, score := range []uint64{10 << 56, 'e' << 56, math.MaxUint64 - 1, math.MaxUint64} {
		set(KeyDelayed("jobs", "eu", score, fmt.Sprintf("late%d", i)))
	}
	want := map[string]int64{}
	for _, cmd := range []domain.Command{"a", "jobs", "jobs/eu", "jobs/eu/pending", "jobs/eu/delayed/x", "jobs/eu/inprog/t0200", "jobs/eu/dlq/t0150", "/jobs", "zz"} {
		set(KeyDLQ(cmd, "acme", "a1"))
		want["codeq:q:"+string(cmd)+":acme:dlq"] = 1
	}
	if got := queueCounts(t, repo, "acme"); !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := queueCounts(t, repo, "eu"); got["codeq:q:jobs:eu:dlq"] != crowd || got["codeq:q:jobs:eu:pending:9"] != crowd/10 || got["codeq:q:jobs:eu:delayed"] != crowd+4 || len(got) != 13 {
		t.Errorf("the crowd: %v", got)
	}
}

// TestQueueListLearnsOfOldCommandsAgain: the names of old commands are kept
// for a while, and one that comes up later shows after that.
func TestQueueListLearnsOfOldCommandsAgain(t *testing.T) {
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	if got := queueCounts(t, repo, "acme"); len(got) != 0 {
		t.Fatalf("an empty store has %v", got)
	}
	if err := db.Set(KeyDLQ("jobs/daily", "acme", "a1"), nil); err != nil {
		t.Fatal(err)
	}
	db.old.asOf = db.old.asOf.Add(-oldCommandsFor)
	if got := queueCounts(t, repo, "acme"); got["codeq:q:jobs/daily:acme:dlq"] != 1 || len(got) != 1 {
		t.Errorf("got %v, want the queue of the old command", got)
	}
	// The last entry goes: the name is still known and has nothing to count.
	if err := db.Delete(KeyDLQ("jobs/daily", "acme", "a1")); err != nil {
		t.Fatal(err)
	}
	if got := queueCounts(t, repo, "acme"); len(got) != 0 {
		t.Errorf("got %v after the entry was removed", got)
	}
}

// A task that a worker takes and gives back while somebody counts is in one queue
// all the time, never in none and never in two.
func TestAMovingTaskIsCountedOnce(t *testing.T) {
	t.Parallel()
	for _, cmd := range []domain.Command{"MOVES", "jobs/moves"} {
		f := newCountFixture(t)
		f.enqueue(t, cmd, 5)
		done := make(chan struct{})
		var worker sync.WaitGroup
		worker.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				task, ok, err := f.repo.Claim(context.Background(), countWorker, []domain.Command{cmd}, 60, 50, 3, countTenant)
				if err == nil && ok {
					_, err = f.repo.Defer(context.Background(), task.ID, countWorker, countTenant, coretask.Deferral{}, coretask.Limits{MaxAttempts: 5, MaxDeferrals: math.MaxInt})
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
		for range 300 {
			stats, err := f.repo.QueueStats(t.Context(), cmd, countTenant)
			if err != nil {
				t.Fatal(err)
			}
			if stats.Ready+stats.InProgress+stats.Delayed != 1 {
				t.Errorf("%s: of one task, the statistics have %d ready, %d in progress and %d delayed", cmd, stats.Ready, stats.InProgress, stats.Delayed)
				break
			}
			queues, err := f.repo.AdminQueues(t.Context(), countTenant)
			if err != nil {
				t.Fatal(err)
			}
			if len(queues) != 1 {
				t.Errorf("%s: the listing has the queues %v for one task", cmd, queues)
				break
			}
			if listed := listedQueues(t, f.repo, domain.QueueQuery{TenantID: countTenant, Limit: 5}); len(listed) != 1 || listed[0].Ready+listed[0].InProgress+listed[0].Delayed != 1 {
				t.Errorf("%s: the list has the queues %+v for one task", cmd, listed)
				break
			}
		}
		close(done)
		worker.Wait()
	}
}
