package pebble

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var errLoading = domain.ErrLeaderUnavailable.Withf("a snapshot is being loaded")

// watchedState is a replicator that knows what each look at the state in the store
// gets.
type watchedState struct {
	Replicator
	looks *atomic.Int64
	// view answers the n-th look, counted from one.
	view func(n int64) (uint64, error)
}

func (r watchedState) View() (uint64, error) { return r.view(r.looks.Add(1)) }
func (watchedState) DurableWrites() bool     { return true }

// While a snapshot replaces the state of a shard, its store has nothing in it, or a
// part. No read takes that for the state, also not one that was under way before.
func TestNothingIsReadWhileTheStateIsReplaced(t *testing.T) {
	ctx := t.Context()
	db := openTestDB(t)
	tasks, results := NewTaskRepository(db, time.UTC, "fixed", 1, 5), NewResultRepository(db, time.UTC)
	schedules, members, cluster := NewScheduleStore(db), NewMemberStore(db), NewClusterStore(db, nil)
	topics := NewTopicStore(db)
	const tenant, cmd = "acme", domain.CmdGenerateMaster
	task, err := tasks.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if err := members.Put(ctx, membership.Member{ID: "node-1", HTTPAddr: "http://node-1"}); err != nil {
		t.Fatal(err)
	}
	storeTopic(t, topics, mustTopic(t, tenant, 1, testNow))
	storeSubscription(t, topics, subscriptionOf(t, tenant, "billing", 1, testNow))
	reads := map[string]func() error{
		"Get": func() error { _, err := db.Get(KeyTask(task.ID)); return err },
		"Has": func() error { _, err := db.Has(KeyTask(task.ID)); return err },
		"Iter": func() error {
			it, err := db.Iter(nil, nil)
			if err == nil {
				err = it.Close()
			}
			return err
		},
		"the heads of the queues": func() error {
			heads, err := db.openQueueHeads(time.Now())
			if err == nil {
				heads.close()
			}
			return err
		},
		"a task":              func() error { _, err := tasks.Get(ctx, task.ID); return err },
		"a task for a result": func() error { _, err := results.GetTask(ctx, task.ID); return err },
		"a list of tasks": func() error {
			_, err := tasks.ListTasks(ctx, cmd, tenant, domain.QueueStateReady, nil, 10, "")
			return err
		},
		"a queue": func() error { _, err := tasks.QueueStats(ctx, cmd, tenant); return err },
		"a list of queues": func() error {
			_, err := tasks.ListQueues(ctx, domain.QueueQuery{TenantID: tenant, Limit: 10})
			return err
		},
		"the schedules":       func() error { _, err := schedules.List(ctx, tenant); return err },
		"a page of schedules": func() error { _, err := schedules.ListPage(ctx, tenant, 10, ""); return err },
		"a page of topics":    func() error { _, err := topics.List(ctx, tenant, 10, ""); return err },
		"a page of subscriptions": func() error {
			_, err := topics.Subscriptions(ctx, tenant, "events", 10, "")
			return err
		},
		"a subscription": func() error { _, err := topics.GetSubscription(ctx, tenant, "events", "billing"); return err },
		"the subscriptions of a publish": func() error {
			_, err := topics.readSubscriptions(ctx, tenant, "events")
			return err
		},
		"the audit trail": func() error { _, err := NewAuditStore(db).List(ctx, audit.Query{Limit: 10}); return err },
		"the callbacks": func() error {
			_, err := NewOutbox(db).List(ctx, tenant, callback.StatePending, 10, "")
			return err
		},
		"the cluster record": func() error { _, _, err := cluster.Load(); return err },
		"the members": func() error {
			db.memberCache().reset()
			_, err := members.All()
			return err
		},
	}

	for _, state := range []struct {
		is   string
		view func(n int64) (uint64, error)
		want error
	}{
		{"is whole", func(int64) (uint64, error) { return 4, nil }, nil},
		{"is being replaced", func(int64) (uint64, error) { return 0, errLoading }, domain.ErrLeaderUnavailable},
		{"was replaced while it was read", func(n int64) (uint64, error) { return uint64(2 * n), nil }, domain.ErrLeaderUnavailable},
		{"began to be replaced while it was read", func(n int64) (uint64, error) {
			if n == 1 {
				return 4, nil
			}
			return 0, errLoading
		}, domain.ErrLeaderUnavailable},
	} {
		for what, read := range reads {
			db.AttachReplicator(watchedState{Replicator: followerReplicator{}, looks: new(atomic.Int64), view: state.view})
			if err := read(); !errors.Is(err, state.want) {
				t.Errorf("%s of a state that %s: %v, want %v", what, state.is, err, state.want)
			}
		}
	}
}

// The leader sends a snapshot to a node that is far behind as soon as the Raft groups of
// it are open, and the node opens its repositories meanwhile. That does not end the start,
// whichever read it meets, and the node goes by the new state afterwards.
func TestANodeOpensWhileItsStateIsReplaced(t *testing.T) {
	const tenant, cmd, held = "acme", domain.CmdGenerateMaster, domain.Command("held")
	for when, view := range map[string]func(look, n int64) (uint64, error){
		"from a look on": func(look, n int64) (uint64, error) {
			if look >= n {
				return 0, errLoading
			}
			return 2, nil
		},
		"between two looks": func(look, n int64) (uint64, error) {
			if look > n {
				return 4, nil
			}
			return 2, nil
		},
	} {
		for n, met := int64(1), true; met; n++ {
			db := openTestDB(t)
			before, err := OpenQueueStateStore(db)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := before.Pause(t.Context(), held, tenant, domain.QueuePause{}); err != nil {
				t.Fatal(err)
			}
			tasks := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
			create := func() string {
				task, err := tasks.Enqueue(t.Context(), cmd, `{}`, 0, "", 5, "", "", "", time.Time{}, tenant)
				if err != nil {
					t.Fatal(err)
				}
				return task.ID
			}
			leased := create()
			if task, _, err := tasks.Claim(t.Context(), "worker-1", []domain.Command{cmd}, 300, 10, 5, tenant); err != nil || task == nil || task.ID != leased {
				t.Fatalf("claimed %+v, %v; want %s", task, err, leased)
			}
			ready := create()

			looks, loaded := new(atomic.Int64), new(atomic.Bool)
			db.AttachReplicator(watchedState{Replicator: &switchReplicator{db: db.Raw()}, looks: looks, view: func(look int64) (uint64, error) {
				if loaded.Load() {
					return 4, nil
				}
				return view(look, n)
			}})
			states, err := OpenQueueStateStore(db)
			if err != nil {
				t.Fatalf("the state is replaced %s, the %dth: the queue states: %v", when, n, err)
			}
			if err := db.SetAbsoluteExpiryCapacity(10, "0"); err != nil {
				t.Fatalf("the state is replaced %s, the %dth: the absolute deadlines: %v", when, n, err)
			}
			tasks, err = OpenTaskRepository(db, time.UTC, "fixed", 1, 5)
			if err != nil {
				t.Fatalf("the state is replaced %s, the %dth: the tasks: %v", when, n, err)
			}
			met = looks.Load() >= n

			loaded.Store(true)
			db.NoteApplied(nil)
			if !states.Paused(held, tenant) {
				t.Errorf("the state is replaced %s, the %dth: the node has forgotten a pause", when, n)
			}
			if task, _, err := tasks.Claim(t.Context(), "worker-2", []domain.Command{cmd}, 300, 10, 5, tenant); err != nil || task == nil || task.ID != ready {
				t.Errorf("the state is replaced %s, the %dth: claimed %+v, %v; want %s", when, n, task, err, ready)
			}
			if _, known := db.Leases.Get(leased); !known {
				t.Errorf("the state is replaced %s, the %dth: the lease of %s is not known", when, n, leased)
			}
		}
	}
}

// failLook lets one look at the state in the stores fail, the n-th from now on. The
// function that is returned ends that, and reports whether there was such a look.
func failLook(n int64, dbs ...*DB) (heal func() bool) {
	looks := new(atomic.Int64)
	for _, db := range dbs {
		db.AttachReplicator(watchedState{Replicator: &switchReplicator{db: db.Raw()}, looks: looks, view: func(look int64) (uint64, error) {
			if look == n {
				return 0, errLoading
			}
			return 4, nil
		}})
	}
	return func() bool {
		for _, db := range dbs {
			db.AttachReplicator(&switchReplicator{db: db.Raw()})
		}
		return looks.Load() >= n
	}
}

// A read that fails says nothing about a task. One that waits for its time is not
// forgotten because of that, whatever read it is.
func TestAReadThatFailsForgetsNoDelayedTask(t *testing.T) {
	const cmd = domain.CmdGenerateMaster
	for n, failed := int64(1), true; failed; n++ {
		f := newCountFixture(t)
		task, err := f.repo.Enqueue(t.Context(), cmd, `{}`, 0, "", 5, "", "", "", time.Now().Add(time.Hour), countTenant)
		if err != nil {
			t.Fatal(err)
		}
		f.skew = 2 * time.Hour
		heal := failLook(n, f.db)
		_, err = f.repo.moveDueDelayedForTenant(t.Context(), cmd, 10, countTenant)
		if failed = heal(); failed != errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Errorf("read %d of the move: failed is %v, and the move says %v", n, failed, err)
		}
		if _, err := f.repo.moveDueDelayedForTenant(t.Context(), cmd, 10, countTenant); err != nil {
			t.Fatal(err)
		}
		if got := f.claim(t, cmd); got == nil || got.ID != task.ID {
			t.Errorf("after read %d of the move has failed the task cannot be claimed", n)
		}
	}
}

// A create that is repeated with its idempotency key does not make a second task
// because the first one could not be read. In a store of several shards the task and its
// key lie on another one than the create looks at first: a release before v0.5.16 has
// stored them, and its form of the key hashes to another shard than the one of today.
// (With two shards the tenant alone decides whether both forms share one.)
func TestAReadThatFailsCreatesNoSecondTask(t *testing.T) {
	const cmd = domain.CmdGenerateMaster
	for _, shards := range []int{1, 3} {
		t.Run(fmt.Sprintf("shards=%d", shards), func(t *testing.T) {
			for n, failed := int64(1), true; failed; n++ {
				dbs, repos := make([]*DB, shards), make([]*TaskRepository, shards)
				for i := range dbs {
					dbs[i] = openTestDB(t)
					repos[i] = NewTaskRepository(dbs[i], time.UTC, "fixed", 1, 5)
				}
				tasks, err := NewShardedTaskRepository(repos)
				if err != nil {
					t.Fatal(err)
				}
				enqueue := tasks.Enqueue
				if shards == 1 {
					enqueue = repos[0].Enqueue
				}
				create := func(key string) (*domain.Task, error) {
					return enqueue(t.Context(), cmd, `{}`, 0, "", 5, key, "", "", time.Time{}, countTenant)
				}
				var key, form string
				for i := 0; form == "" || shards > 1 && tasks.shardOf(key) == tasks.shardOf(form); i++ {
					key = fmt.Sprintf("once-%d", i)
					form = coretask.TenantIdempotencyKey(countTenant, key)
				}
				first, err := create(key)
				if err != nil {
					t.Fatal(err)
				}
				heal := failLook(n, dbs...)
				again, err := create(form)
				failed = heal()
				switch {
				case err == nil && again.ID != first.ID:
					t.Errorf("there is a second task; read %d failed: %v", n, failed)
				case failed && errors.Is(err, domain.ErrLeaderUnavailable): // the client asks again
				case err != nil:
					t.Errorf("read %d failed: %v, and the create says %v", n, failed, err)
				}
			}
		})
	}
}
