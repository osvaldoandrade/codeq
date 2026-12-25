package pebble

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A waiting task can go while its claim hint is still queued, and its ID can be
// used again at once (#839). A hint leads only to the index entry it was made
// for: the hint of the old task leads nowhere, and the new task has an entry and
// a hint of its own.

// hintClaims are the two ways to take tasks off a queue. Both ask for one task,
// so a claim that gives up at a hint that leads nowhere comes back with nothing.
var hintClaims = map[string]func(ctx context.Context, r *TaskRepository, cmds ...domain.Command) ([]*domain.Task, error){
	"claim": func(ctx context.Context, r *TaskRepository, cmds ...domain.Command) ([]*domain.Task, error) {
		task, ok, err := r.Claim(ctx, countWorker, cmds, 60, 50, 3, countTenant)
		if !ok {
			return nil, err
		}
		return []*domain.Task{task}, err
	},
	"batch claim": func(ctx context.Context, r *TaskRepository, cmds ...domain.Command) ([]*domain.Task, error) {
		return r.ClaimMany(ctx, countWorker, cmds, 60, 1, 50, 3, countTenant)
	},
}

// createNamed creates a task under the given ID.
func (f *countFixture) createNamed(t *testing.T, id string, cmd domain.Command, priority int, visibleAt time.Time) {
	t.Helper()
	task, err := f.repo.Enqueue(context.Background(), cmd, `{}`, priority, "", 5, "", "", id, visibleAt, countTenant)
	if err != nil || task.ID != id || task.Command != cmd {
		t.Fatalf("create %s under %s: %+v, %v", id, cmd, task, err)
	}
}

func (f *countFixture) remove(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := f.repo.DeleteTask(context.Background(), id); err != nil {
			t.Fatalf("delete %s: %v", id, err)
		}
	}
}

// expectClaim holds one claim of cmds to the tasks want, in order.
func (f *countFixture) expectClaim(t *testing.T, way string, cmds []domain.Command, want ...string) {
	t.Helper()
	tasks, err := hintClaims[way](context.Background(), f.repo, cmds...)
	if err != nil {
		t.Fatalf("%s of %v: %v", way, cmds, err)
	}
	got := make([]string, len(tasks))
	for i, task := range tasks {
		got[i] = task.ID
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s of %v took %v, want %v", way, cmds, got, want)
	}
}

// expectHeld requires that a worker holds the task id of cmd, that the task has
// no other entry in the index, and that no hint is left.
func (f *countFixture) expectHeld(t *testing.T, id string, cmd domain.Command) {
	t.Helper()
	if task := f.stored(t, id); task.Status != domain.StatusInProgress || task.Command != cmd {
		t.Fatalf("task %+v, want it in progress under %s", task, cmd)
	}
	want := []string{string(KeyInprog(cmd, countTenant, id))}
	if entries := indexKeys(t, f.db, id); !slices.Equal(entries, want) {
		t.Fatalf("entries of %s: %q, want %q", id, entries, want)
	}
	requireEmptyDispatch(t, f.repo)
}

// reuseFixtures are a store of its own and the leader of a Raft group.
func reuseFixtures(t *testing.T) map[string]*countFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	leader, _ := raftLeader(t, openRaftVoters(t, ctx, 1))
	return map[string]*countFixture{
		"standalone": newCountFixture(t),
		"raft":       {db: leader.db, repo: leader.tasks},
	}
}

// TestReusedIDIsDeliveredOnceFromItsOwnQueue: whatever the new task shares with
// the old one, it is delivered once, by the queue and at the priority it was
// created with, and neither task leaves an entry behind.
func TestReusedIDIsDeliveredOnceFromItsOwnQueue(t *testing.T) {
	const oldPriority, between = 5, 3
	for store, f := range reuseFixtures(t) {
		for way := range hintClaims {
			for name, again := range map[string]struct {
				moved    bool // to another command
				priority int
			}{
				"the same queue":     {false, oldPriority},
				"another command":    {true, oldPriority},
				"another priority":   {false, between - 1},
				"both are different": {true, between - 1},
			} {
				t.Run(store+"/"+way+"/"+name, func(t *testing.T) {
					run := fmt.Sprintf("%s-%s-%v-%d", store, way[:5], again.moved, again.priority)
					id, first := "reused-"+run, domain.Command("old-"+run)
					second := first
					if again.moved {
						second = domain.Command("new-" + run)
					}
					f.createNamed(t, id, first, oldPriority, time.Time{})
					f.remove(t, id)
					f.createNamed(t, id, second, again.priority, time.Time{})
					f.createNamed(t, "between-"+run, second, between, time.Time{})

					if again.moved {
						f.expectClaim(t, way, []domain.Command{first})
					}
					want := []string{id, "between-" + run}
					if again.priority < between {
						slices.Reverse(want)
					}
					for _, next := range want {
						f.expectClaim(t, way, []domain.Command{second}, next)
					}
					f.expectClaim(t, way, []domain.Command{first, second})
					f.expectHeld(t, id, second)
				})
			}
		}
	}
}

// TestReusedIDWithADelayIsNotDeliveredEarly: the new task waits for its time,
// although a hint of the old one is there at once.
func TestReusedIDWithADelayIsNotDeliveredEarly(t *testing.T) {
	const id, cmd = "reused-later", domain.Command("reused-with-delay")
	for way := range hintClaims {
		t.Run(way, func(t *testing.T) {
			f := newCountFixture(t)
			f.createNamed(t, id, cmd, 0, time.Time{})
			f.remove(t, id)
			f.createNamed(t, id, cmd, 0, time.Now().Add(30*time.Second))
			f.expectClaim(t, way, []domain.Command{cmd})
			f.skew = time.Minute
			f.expectClaim(t, way, []domain.Command{cmd}, id)
			f.expectClaim(t, way, []domain.Command{cmd})
			f.expectHeld(t, id, cmd)
		})
	}
}

// TestReusedIDInAnOverflowedQueue: a queue too deep for its hints finds its
// tasks in the index. The hint another queue holds for the old task does not
// hide the new one there.
func TestReusedIDInAnOverflowedQueue(t *testing.T) {
	const id, first, second = "reused-deep", domain.Command("old-deep"), domain.Command("new-deep")
	for way := range hintClaims {
		t.Run(way, func(t *testing.T) {
			f := newCountFixture(t)
			f.repo.hintCap = 1
			f.createNamed(t, id, first, 0, time.Time{})
			f.createNamed(t, "deep-1", second, 0, time.Time{})
			f.createNamed(t, "deep-2", second, 0, time.Time{})
			f.remove(t, id)
			f.createNamed(t, id, second, 0, time.Time{})
			for _, next := range []string{"deep-1", "deep-2", id} {
				f.expectClaim(t, way, []domain.Command{second}, next)
			}
			f.expectClaim(t, way, []domain.Command{first, second})
			f.expectHeld(t, id, second)
		})
	}
}

// replaceUnder deletes the task id, and again creates the next one under its ID,
// after take has found the old task and before it has the stripe of the task.
func (f *countFixture) replaceUnder(t *testing.T, id string, again, take func()) {
	t.Helper()
	found := make(chan struct{}, 1)
	f.db.stripes.onWait = func() {
		select {
		case found <- struct{}{}:
		default:
		}
	}
	stripe := f.db.lockTask(id)
	done := make(chan struct{})
	go func() {
		defer close(done)
		take()
	}()
	select {
	case <-found:
	case <-done:
		t.Fatalf("nothing waited for the stripe of %s", id)
	case <-time.After(wait.DefaultTimeout):
		t.Fatalf("nothing got to the stripe of %s", id)
	}
	b := f.db.Batch()
	defer b.Close()
	removal := []error{b.Delete(KeyTask(id), nil)}
	for _, entry := range indexKeys(t, f.db, id) {
		removal = append(removal, b.Delete([]byte(entry), nil))
	}
	if err := errors.Join(append(removal, f.db.CommitBatch(b))...); err != nil {
		t.Fatalf("remove %s: %v", id, err)
	}
	again()
	stripe.Unlock()
	<-done
	f.db.stripes.onWait = nil
}

// TestHintIsCheckedUnderTheStripe: the task goes and its ID is used again after
// a claim has popped the hint and before it has the stripe of the task. The
// claim takes nothing. The hint of the new task, which was published while the
// old one was in flight, is not lost.
func TestHintIsCheckedUnderTheStripe(t *testing.T) {
	const id, first, second = "reused-late", domain.Command("old-late"), domain.Command("new-late")
	for way := range hintClaims {
		t.Run(way, func(t *testing.T) {
			f := newCountFixture(t)
			f.createNamed(t, id, first, 0, time.Time{})
			f.replaceUnder(t, id, func() {
				f.createNamed(t, id, second, 0, time.Time{})
			}, func() {
				if tasks, err := hintClaims[way](context.Background(), f.repo, first); err != nil || len(tasks) != 0 {
					t.Errorf("%s of %s took %v, %v; want nothing", way, first, tasks, err)
				}
			})
			f.expectClaim(t, way, []domain.Command{first})
			f.expectClaim(t, way, []domain.Command{second}, id)
			f.expectHeld(t, id, second)
		})
	}
}

// TestDueEntryIsCheckedUnderTheStripe: a delayed task whose time has come goes
// and its ID is used again while the move to the ready tasks is on its way. The
// new task, which has a delay too, waits for its own time and in its own queue.
func TestDueEntryIsCheckedUnderTheStripe(t *testing.T) {
	const id, first = "reused-due", domain.Command("old-due")
	for name, second := range map[string]domain.Command{"the same queue": first, "another command": "new-due"} {
		t.Run(name, func(t *testing.T) {
			f := newCountFixture(t)
			f.createNamed(t, id, first, 0, time.Now().Add(30*time.Second))
			f.skew = time.Minute
			f.replaceUnder(t, id, func() {
				f.createNamed(t, id, second, 0, time.Now().Add(time.Hour))
			}, func() {
				if moved, err := f.repo.moveDueDelayedForTenant(context.Background(), first, 10, countTenant); err != nil || moved != 0 {
					t.Errorf("moved %d tasks, %v; want none", moved, err)
				}
			})
			f.expectClaim(t, "claim", []domain.Command{first, second})
			f.skew = 2 * time.Hour
			f.expectClaim(t, "claim", []domain.Command{second}, id)
			f.expectClaim(t, "claim", []domain.Command{first, second})
			f.expectHeld(t, id, second)
		})
	}
}

// TestEntryOfAnotherQueueIsDropped: before v0.6.0 a reused ID could leave the
// entry of its second task in the index, and after a restart that entry has a
// hint. When the ID is used once more, for another command, the entry leads to a
// task that is not in its queue.
func TestEntryOfAnotherQueueIsDropped(t *testing.T) {
	const id = "reused-thrice"
	// The rebuild goes through the queues by name: the entry that was left
	// behind comes before the one of the task, and after it.
	for _, cmds := range [][2]domain.Command{{"a-left", "b-now"}, {"b-left", "a-now"}} {
		left, now := cmds[0], cmds[1]
		for way := range hintClaims {
			t.Run(string(left)+"/"+way, func(t *testing.T) {
				f := newCountFixture(t)
				entry := KeyPending(left, countTenant, 0, f.db.NextSeq(), id)
				if err := f.db.Set(entry, nil); err != nil {
					t.Fatal(err)
				}
				f.createNamed(t, id, now, 0, time.Time{})
				f.repo = NewTaskRepository(f.db, time.UTC, "fixed", 1, 5)

				f.expectClaim(t, way, []domain.Command{left})
				if kept, err := f.db.Has(entry); err != nil || kept {
					t.Fatalf("the entry that leads nowhere is still there: %v, %v", kept, err)
				}
				f.expectClaim(t, way, []domain.Command{now}, id)
				f.expectHeld(t, id, now)
			})
		}
	}
}

// TestDueEntryOfAnotherQueueIsDropped: the same for an entry of the delayed
// tasks. The task keeps the entry it has in its own queue.
func TestDueEntryOfAnotherQueueIsDropped(t *testing.T) {
	const id, left, now = "reused-thrice", domain.Command("a-left"), domain.Command("b-now")
	f := newCountFixture(t)
	entry := KeyDelayed(left, countTenant, unixSeconds(time.Now())-1, id)
	if err := f.db.Set(entry, nil); err != nil {
		t.Fatal(err)
	}
	f.repo.NoteDelayed(left, countTenant)
	f.createNamed(t, id, now, 0, time.Now().Add(30*time.Second))

	f.expectClaim(t, "claim", []domain.Command{left, now})
	if kept, err := f.db.Has(entry); err != nil || kept {
		t.Fatalf("the entry that leads nowhere is still there: %v, %v", kept, err)
	}
	f.skew = time.Minute
	f.expectClaim(t, "claim", []domain.Command{now}, id)
	f.expectHeld(t, id, now)
}

// TestDeletedTasksDoNotHideTheNextOne: hints that lead nowhere cost a claim
// neither its inspection budget nor a place in its batch, however many there
// are. The first claim after a mass deletion gets the task behind them.
func TestDeletedTasksDoNotHideTheNextOne(t *testing.T) {
	const deleted = 4 * defaultInspectLimit
	for name, hintCap := range map[string]int{"every task has a hint": maxHintsPerQueue, "the queue is too deep": 7} {
		for way := range hintClaims {
			t.Run(name+"/"+way, func(t *testing.T) {
				f := newCountFixture(t)
				f.repo.hintCap = hintCap
				const cmd = domain.Command("mass-deletion")
				ids := make([]string, deleted)
				for i := range ids {
					ids[i] = f.enqueue(t, cmd, 5).ID
				}
				f.remove(t, ids...)
				next := f.enqueue(t, cmd, 5)
				f.expectClaim(t, way, []domain.Command{cmd}, next.ID)
				f.expectClaim(t, way, []domain.Command{cmd})
				f.expectHeld(t, next.ID, cmd)
			})
		}
	}
}

// TestBatchIsFilledPastDeletedTasks: a batch claim gets as many tasks as it
// asked for while there are that many, in order and in one commit.
func TestBatchIsFilledPastDeletedTasks(t *testing.T) {
	f := newCountFixture(t)
	const cmd, batch = domain.Command("thinned-out"), 10
	var kept, removed []string
	for i := range 5 * batch {
		if id := f.enqueue(t, cmd, 5).ID; i%5 == 4 {
			kept = append(kept, id)
		} else {
			removed = append(removed, id)
		}
	}
	f.remove(t, removed...)
	commits := 0
	f.db.onWrite = func() { commits++ }
	tasks, err := f.repo.ClaimMany(context.Background(), countWorker, []domain.Command{cmd}, 60, batch, 50, 3, countTenant)
	f.db.onWrite = nil
	if err != nil {
		t.Fatalf("batch claim: %v", err)
	}
	got := make([]string, len(tasks))
	for i, task := range tasks {
		got[i] = task.ID
	}
	requireOrder(t, got, kept)
	if commits != 1 {
		t.Fatalf("the batch took %d commits, want 1", commits)
	}
	requireEmptyDispatch(t, f.repo)
}

// callerLeaves is a context that ends once it has been asked a number of times.
type callerLeaves struct {
	context.Context
	left int
}

func (c *callerLeaves) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

// TestClaimAmongDeletedTasksEndsWithItsCaller: a claim that is on its way past
// hints that lead nowhere stops when nobody waits for it any more, and the task
// behind them is still there for the next one.
func TestClaimAmongDeletedTasksEndsWithItsCaller(t *testing.T) {
	const deleted, asked = 300, 100
	for way, claim := range hintClaims {
		t.Run(way, func(t *testing.T) {
			f := newCountFixture(t)
			const cmd = domain.Command("caller-leaves")
			ids := make([]string, deleted)
			for i := range ids {
				ids[i] = f.enqueue(t, cmd, 5).ID
			}
			f.remove(t, ids...)
			next := f.enqueue(t, cmd, 5)
			tasks, err := claim(&callerLeaves{context.Background(), asked}, f.repo, cmd)
			if !errors.Is(err, context.Canceled) || len(tasks) != 0 {
				t.Fatalf("%s for a caller that left: %v, %v", way, tasks, err)
			}
			if hints := f.repo.DispatchFootprint(); hints.Hints < deleted-asked || hints.InFlight != 0 {
				t.Fatalf("%+v left; want at most %d hints gone and none in flight", hints, asked)
			}
			f.expectClaim(t, way, []domain.Command{cmd}, next.ID)
			f.expectHeld(t, next.ID, cmd)
		})
	}
}
