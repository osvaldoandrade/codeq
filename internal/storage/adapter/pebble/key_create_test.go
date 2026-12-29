package pebble

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Creates with a concurrency key, on a store with one shard and on one with four.

const keyedCmd = domain.Command("Keyed-Creates")

// keyedStores are the two stores a server can have.
var keyedStores = map[string]func(*testing.T) dedupeRepo{
	"one shard": func(t *testing.T) dedupeRepo {
		t.Helper()
		return NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	},
	"four shards": func(t *testing.T) dedupeRepo {
		t.Helper()
		return newShardedDedupeRepo(t)
	},
}

// keyedCreate is a create. Its idempotency key is the one of the client.
type keyedCreate struct {
	tenant           string // tenant-a without one
	cmd              domain.Command
	concurrencyKey   string
	idempotencyKey   string
	deduplicationKey string
	taskID           string
}

func (c keyedCreate) in(repo dedupeRepo) (*domain.Task, error) {
	if c.tenant == "" {
		c.tenant = dedupeTenant
	}
	if c.cmd == "" {
		c.cmd = keyedCmd
	}
	ctx := coretask.WithConcurrency(context.Background(), c.concurrencyKey, 0)
	stored := coretask.TenantIdempotencyKey(c.tenant, c.idempotencyKey)
	return repo.Enqueue(ctx, c.cmd, `{}`, 0, "", 5, stored, c.deduplicationKey, c.taskID, time.Time{}, c.tenant)
}

// The two keys that make a create repeatable count within the concurrency key. The
// number of shards does not change what a create answers, although the shard of the
// concurrency key is the only one that is asked.
func TestCreateKeysCountWithinTheConcurrencyKey(t *testing.T) {
	t.Parallel()
	for store, open := range keyedStores {
		for name, with := range map[string]func(c keyedCreate) keyedCreate{
			"idempotency key":   func(c keyedCreate) keyedCreate { c.idempotencyKey = "order-1"; return c },
			"deduplication key": func(c keyedCreate) keyedCreate { c.deduplicationKey = "order-1"; return c },
		} {
			t.Run(store+", "+name, func(t *testing.T) {
				t.Parallel()
				repo := open(t)
				create := func(c keyedCreate) string {
					t.Helper()
					task, err := with(c).in(repo)
					if err != nil {
						t.Fatal(err)
					}
					if task.ConcurrencyKey != c.concurrencyKey {
						t.Fatalf("a create with the concurrency key %q answers with a task of %q", c.concurrencyKey, task.ConcurrencyKey)
					}
					return task.ID
				}
				creates := []keyedCreate{
					{concurrencyKey: "customer-1"},
					{concurrencyKey: "customer-2"},
					{},
					{concurrencyKey: "customer-1", cmd: "another"},
					{concurrencyKey: "customer-1", tenant: "tenant-b"},
				}
				var ids []string
				for _, c := range creates {
					ids = append(ids, create(c))
				}
				if slices.Sort(ids); len(slices.Compact(slices.Clone(ids))) != len(creates) {
					t.Fatalf("creates that differ in the concurrency key, the command or the tenant made the tasks %v", ids)
				}
				for _, c := range creates {
					if id := create(c); !slices.Contains(ids, id) {
						t.Fatalf("the repeated create %+v made the task %s", c, id)
					}
				}
				first := create(creates[0])
				if id := create(keyedCreate{concurrencyKey: "customer-1", cmd: domain.Command(strings.ToUpper(string(keyedCmd)))}); id != first {
					t.Fatalf("the command in another spelling made the task %s, want %s", id, first)
				}
			})
		}
	}
}

// Retries of one create that run into each other make one task.
func TestConcurrentRetriesOfAKeyedCreate(t *testing.T) {
	t.Parallel()
	for store, open := range keyedStores {
		t.Run(store, func(t *testing.T) {
			t.Parallel()
			repo := open(t)
			var mu sync.Mutex
			var clients sync.WaitGroup
			ids := map[string]map[string]bool{}
			for i := range 48 {
				c := keyedCreate{concurrencyKey: "customer-1"}
				name := "idempotency"
				if i%2 == 0 {
					c.idempotencyKey = "order-1"
				} else {
					c.deduplicationKey, name = "order-1", "deduplication"
				}
				clients.Go(func() {
					task, err := c.in(repo)
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					defer mu.Unlock()
					if ids[name] == nil {
						ids[name] = map[string]bool{}
					}
					ids[name][task.ID] = true
				})
			}
			clients.Wait()
			if len(ids["idempotency"]) != 1 || len(ids["deduplication"]) != 1 {
				t.Fatalf("one create, repeated at the same time, made the tasks %v", ids)
			}
			if n := readyCount(t, repo, keyedCmd, dedupeTenant); n != 2 {
				t.Fatalf("%d tasks wait, want one for each of the two creates", n)
			}
		})
	}
}

// The deduplication key is free again once its task has been claimed, and the next
// task has it for itself.
func TestClaimFreesTheDeduplicationKeyOfAKeyedTask(t *testing.T) {
	t.Parallel()
	for store, open := range keyedStores {
		for name, claim := range map[string]func(repo dedupeRepo) (*domain.Task, error){
			"claim": func(repo dedupeRepo) (*domain.Task, error) {
				task, _, err := repo.Claim(context.Background(), countWorker, []domain.Command{keyedCmd}, 60, 50, 3, dedupeTenant)
				return task, err
			},
			"batch claim": func(repo dedupeRepo) (*domain.Task, error) {
				tasks, err := repo.ClaimMany(context.Background(), countWorker, []domain.Command{keyedCmd}, 60, 1, 50, 3, dedupeTenant)
				if len(tasks) != 1 {
					return nil, err
				}
				return tasks[0], err
			},
		} {
			t.Run(store+", "+name, func(t *testing.T) {
				t.Parallel()
				repo := open(t)
				c := keyedCreate{concurrencyKey: "customer-1", deduplicationKey: "sync"}
				first, err := c.in(repo)
				if err != nil {
					t.Fatal(err)
				}
				if task, err := claim(repo); err != nil || task == nil || task.ID != first.ID {
					t.Fatalf("claimed %+v, %v; want %s", task, err, first.ID)
				}
				if left := mappingsOf(t, repo); len(left) != 0 {
					t.Fatalf("the claim left the mappings %q", left)
				}
				second, err := c.in(repo)
				if err != nil || second.ID == first.ID {
					t.Fatalf("the create after the claim: %+v, %v; want a new task", second, err)
				}
				if third, err := c.in(repo); err != nil || third.ID != second.ID {
					t.Fatalf("the create while that task waits: %+v, %v; want %s", third, err, second.ID)
				}
			})
		}
	}
}

// shardsOf returns the stores of a repository.
func shardsOf(t *testing.T, repo dedupeRepo) []*TaskRepository {
	t.Helper()
	switch repo := repo.(type) {
	case *TaskRepository:
		return []*TaskRepository{repo}
	case *ShardedTaskRepository:
		return repo.shards
	default:
		t.Fatalf("no stores in a %T", repo)
		return nil
	}
}

// mappingsOf returns the deduplication mappings of every store of a repository.
func mappingsOf(t *testing.T, repo dedupeRepo) []string {
	t.Helper()
	var found []string
	for _, shard := range shardsOf(t, repo) {
		for key := range storeContents(t, shard.db) {
			if strings.HasPrefix(key, pDedupe) {
				found = append(found, key)
			}
		}
	}
	return found
}

// All tasks of a key are on one shard, together with the mappings of their creates.
// Where that is follows from the names alone, and stored tasks depend on it: this
// test must not change.
func TestTasksOfAKeyShareAShard(t *testing.T) {
	t.Parallel()
	repo := newShardedDedupeRepo(t)
	used := map[int]int{}
	for i := range 40 {
		key := fmt.Sprintf("customer-%d", i)
		want := repo.shardOfKey(keyedCmd, dedupeTenant, key)
		used[want]++
		for n, c := range []keyedCreate{
			{},
			{idempotencyKey: "order"},
			{deduplicationKey: "order"},
			{cmd: domain.Command(strings.ToLower(string(keyedCmd)))},
		} {
			c.concurrencyKey = key
			task, err := c.in(repo)
			if err != nil {
				t.Fatal(err)
			}
			if got := repo.shardOf(task.ID); got != want {
				t.Fatalf("task %d of %s is on shard %d, want %d", n, key, got, want)
			}
		}
		for i, shard := range repo.shards {
			for name, value := range storeContents(t, shard.db) {
				if (strings.HasPrefix(name, pIdempo) || strings.HasPrefix(name, pDedupe)) && repo.shardOf(value) != i {
					t.Fatalf("shard %d maps %q to a task of shard %d", i, name, repo.shardOf(value))
				}
			}
		}
	}
	if len(used) != 4 {
		t.Fatalf("40 keys are on the shards %v, want some on each", used)
	}
	for _, golden := range []struct {
		cmd         domain.Command
		tenant, key string
		shard       int
	}{
		{"render", "acme", "customer-1", 3},
		{"Render", "acme", "customer-1", 3},
		{"render", "acme", "customer-2", 2},
		{"render", "acme", "customer-3", 1},
		{"render", "acme", "customer-4", 0},
		{"render", "globex", "customer-1", 2},
		{"resize", "acme", "customer-1", 3},
		{"render", "", "customer-1", 2},
	} {
		if got := repo.shardOfKey(golden.cmd, golden.tenant, golden.key); got != golden.shard {
			t.Errorf("%+v is on shard %d", golden, got)
		}
	}
}

// The limit of a key and the order of its tasks hold on every store, for claims
// that look at the shards in turn.
func TestKeysHoldOnEveryStore(t *testing.T) {
	t.Parallel()
	for store, open := range keyedStores {
		t.Run(store, func(t *testing.T) {
			t.Parallel()
			repo := open(t)
			for _, shard := range shardsOf(t, repo) {
				withPolicy(strings.ToLower(string(keyedCmd)), orderedPolicy, shard.db)
			}
			const keys, each = 6, 5
			var want [keys][]string
			for range each {
				for k := range want {
					task, err := keyedCreate{concurrencyKey: fmt.Sprintf("customer-%d", k)}.in(repo)
					if err != nil {
						t.Fatal(err)
					}
					want[k] = append(want[k], task.ID)
				}
			}
			ctx := context.Background()
			for turn := range each {
				tasks, err := repo.ClaimMany(ctx, countWorker, []domain.Command{keyedCmd}, 60, 100, 50, 3, dedupeTenant)
				if err != nil {
					t.Fatal(err)
				}
				var first []string
				for k := range want {
					first = append(first, want[k][turn])
				}
				if got := idsOf(tasks...); !sameElements(got, first) {
					t.Fatalf("turn %d: claimed %v, want the first task of every key %v", turn, got, first)
				}
				for _, task := range tasks {
					if _, err := repo.Nack(ctx, task.ID, countWorker, dedupeTenant, coretask.Nack{}, coretask.Limits{MaxAttempts: 5}); err != nil {
						t.Fatal(err)
					}
				}
				for range first { // the ones that were given back come first again
					task, ok, err := repo.Claim(ctx, countWorker, []domain.Command{keyedCmd}, 60, 50, 3, dedupeTenant)
					if err != nil || !ok || !slices.Contains(first, task.ID) {
						t.Fatalf("turn %d: claimed %+v, %v, want one of %v", turn, task, err, first)
					}
					if err := repo.DeleteTask(ctx, task.ID); !errors.Is(err, domain.ErrTaskInProgress) {
						t.Fatalf("delete of a running task: %v", err)
					}
				}
				if task, ok, err := repo.Claim(ctx, countWorker, []domain.Command{keyedCmd}, 60, 50, 3, dedupeTenant); err != nil || ok {
					t.Fatalf("turn %d: claimed %+v, %v although a task of every key runs", turn, task, err)
				}
				for _, id := range first {
					if _, err := repo.Nack(ctx, id, countWorker, dedupeTenant, coretask.Nack{NotRetryable: true}, coretask.Limits{}); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func sameElements(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// The ID of a task and its concurrency key both say on which shard it is. So a
// client can choose both only where there is one shard.
func TestNamedTaskWithAConcurrencyKey(t *testing.T) {
	t.Parallel()
	c := keyedCreate{concurrencyKey: "customer-1", taskID: "invoice-7"}
	one := keyedStores["one shard"](t)
	for range 2 {
		if task, err := c.in(one); err != nil || task.ID != c.taskID || task.ConcurrencyKey != c.concurrencyKey {
			t.Fatalf("one shard: %+v, %v", task, err)
		}
	}
	four := keyedStores["four shards"](t)
	if task, err := c.in(four); !errors.Is(err, domain.ErrTaskIDWithConcurrencyKey) || task != nil {
		t.Fatalf("four shards: %+v, %v; want %v", task, err, domain.ErrTaskIDWithConcurrencyKey)
	}
	for _, shard := range shardsOf(t, four) {
		if left := storeContents(t, shard.db); len(left) != 0 {
			t.Fatalf("the refused create wrote %v", left)
		}
	}
}

// The mapping of a keyed create is never the one of another create.
func TestKeyDedupeWithinIsUnambiguous(t *testing.T) {
	t.Parallel()
	names := []string{"", "a", "b", "ab", "a/b", "\x01a", "a\x01b"}
	seen := map[string][4]string{}
	for _, tenant := range names {
		for _, cmd := range names {
			for _, concurrencyKey := range names {
				for _, key := range names {
					mapping := string(KeyDedupeWithin(domain.Command(cmd), tenant, concurrencyKey, key))
					from := [4]string{tenant, cmd, concurrencyKey, key}
					if other, taken := seen[mapping]; taken {
						t.Fatalf("%q and %q have one mapping", from, other)
					}
					seen[mapping] = from
				}
			}
		}
	}
}
