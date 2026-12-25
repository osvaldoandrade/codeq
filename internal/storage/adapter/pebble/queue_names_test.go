package pebble

import (
	"context"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The words queue keys use for their states. A command and a tenant may be
// called like one, and every key has to be read back to what it was written
// for all the same.
var stateWords = []string{"pending", "delayed", "inprog", "dlq"}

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

// expectFound holds a repository that has just read the index to one ready
// task, one delayed task and one lease of q.
func (q queueFixture) expectFound(t *testing.T, repo *TaskRepository, when string) {
	t.Helper()
	if _, held := repo.db.Leases.Get(q.leased); !held {
		t.Errorf("%s: the lease was not found", when)
	}
	if n := repo.delayedCounter(q.cmd, q.tenant).Load(); n != 1 {
		t.Errorf("%s: %d delayed tasks found, want 1", when, n)
	}
	if hint, ok := repo.popHint(q.cmd, q.tenant, 3); !ok || hint.id != q.ready {
		t.Errorf("%s: ready task %+v ok=%v, want %s", when, hint, ok, q.ready)
	}
}

// TestQueuesAreFoundAgainWhateverTheirNames: the ready tasks, the delayed ones
// and the leases of every queue are found again when a server starts and when
// it becomes the leader.
func TestQueuesAreFoundAgainWhateverTheirNames(t *testing.T) {
	names := append([]string{"render"}, stateWords...)
	for _, cmd := range names {
		for _, tenant := range append([]string{scopeTenantA, ""}, stateWords...) {
			t.Run(cmd+" of "+tenant, func(t *testing.T) {
				db := openTestDB(t)
				q := fillQueue(t, NewTaskRepository(db, time.UTC, "fixed", 1, 5), domain.Command(cmd), tenant)

				db.Leases.Clear()
				q.expectFound(t, NewTaskRepository(db, time.UTC, "fixed", 1, 5), "after a start")

				repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
				repo.dispatchMu.Lock()
				err := repo.rebuildLocked()
				repo.dispatchMu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				q.expectFound(t, repo, "after an election")
				got, ok, err := NewTaskRepository(db, time.UTC, "fixed", 1, 5).Claim(context.Background(), scopeWorker, []domain.Command{q.cmd}, 600, 50, 1, tenant)
				if err != nil || !ok || got.ID != q.ready {
					t.Errorf("claim: %+v ok=%v err=%v, want %s", got, ok, err, q.ready)
				}
			})
		}
	}
}

// TestStateIndexReadsKeysFromTheirEnd: every key has its state segment right
// behind the command and the tenant it was written for, and is no entry of
// another state.
func TestStateIndexReadsKeysFromTheirEnd(t *testing.T) {
	commands := append([]string{"render", "jobs/daily"}, stateWords...)
	for _, word := range stateWords {
		commands = append(commands, "jobs/"+word, word+"/jobs", "a/b/"+word, "a/b/"+word+"/c", word+"/"+word)
	}
	segments := map[string]int{segPending: pendingFixed, segDelayed: delayedFixed, segInprog: inprogFixed}
	for _, cmd := range commands {
		for _, tenant := range append([]string{"ab", ""}, stateWords...) {
			for _, id := range []string{"a", "t1", "abcde", "pending", "0b5e8a52-6b0c-4f5e-9d53-3f1f0a7c2b11"} {
				c := domain.Command(cmd)
				keys := map[string][]byte{
					segPending: KeyPending(c, tenant, 9, 0x2f2f, id),
					segDelayed: KeyDelayed(c, tenant, 0x2f2f2f2f, id),
					segInprog:  KeyInprog(c, tenant, id),
					segDLQ:     KeyDLQ(c, tenant, id),
				}
				for state, key := range keys {
					for segment, fixed := range segments {
						want := -1
						if segment == state {
							want = len(queueBase(c, tenant))
						}
						if got := stateIndex(key, []byte(segment), fixed); got != want {
							t.Fatalf("%q as an entry of %s: segment at %d, want %d", key, segment, got, want)
						}
					}
				}
			}
		}
	}
	for _, key := range []string{"", "codeq/q/", "codeq/q/pending/", "codeq/q/pending/a", "codeq/q/a/pending/b", "codeq/q/delayed/12345678/a"} {
		for segment, fixed := range segments {
			if got := stateIndex([]byte(key), []byte(segment), fixed); got != -1 {
				t.Errorf("%q is read as an entry of %s at %d", key, segment, got)
			}
		}
	}
}
