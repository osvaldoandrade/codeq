package pebble

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// enqueueWith creates a ready task of the listed command that carries metadata.
func enqueueWith(t *testing.T, repo repository.TaskRepository, prio int, metadata map[string]string, tenant string) *domain.Task {
	t.Helper()
	task, err := repo.Enqueue(domain.WithTaskMetadata(context.Background(), metadata), domain.CmdGenerateMaster, `{}`, prio, "", 3, "", "", "", time.Time{}, tenant)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return task
}

// TestListFiltersByMetadata: a filter keeps the tasks that carry all of its
// entries, in listing order and on every page size, and none of another tenant.
func TestListFiltersByMetadata(t *testing.T) {
	repo := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	billing := map[string]string{"owner": "billing"}
	invoice := map[string]string{"owner": "billing", "kind": "invoice"}

	low := enqueueWith(t, repo, 1, invoice, listTenant)
	enqueueWith(t, repo, 1, nil, listTenant)
	high := enqueueWith(t, repo, 9, map[string]string{"owner": "billing", "kind": "refund"}, listTenant)
	enqueueWith(t, repo, 9, map[string]string{"owner": "shipping", "kind": "invoice"}, listTenant)
	mid := enqueueWith(t, repo, 5, map[string]string{"owner": "billing", "kind": "invoice", "note": ""}, listTenant)
	enqueueWith(t, repo, 5, map[string]string{"Owner": "billing"}, listTenant)
	enqueueWith(t, repo, 5, map[string]string{"owner": "Billing"}, listTenant)
	theirs := enqueueWith(t, repo, 5, invoice, listOtherTenant)

	for name, tc := range map[string]struct {
		filter map[string]string
		want   []string
	}{
		"one entry":            {billing, idsOf(high, mid, low)},
		"all entries match":    {invoice, idsOf(mid, low)},
		"an empty value":       {map[string]string{"note": ""}, idsOf(mid)},
		"a value nobody has":   {map[string]string{"owner": "nobody"}, nil},
		"a key nobody has":     {map[string]string{"team": ""}, nil},
		"one of two entries":   {map[string]string{"owner": "shipping", "kind": "refund"}, nil},
		"an empty filter":      {map[string]string{}, listAll(t, repo, domain.QueueStateReady, listTenant, 100)},
		"part of a value only": {map[string]string{"owner": "bill"}, nil},
	} {
		for _, size := range []int{1, 2, 3, 100} {
			t.Run(name, func(t *testing.T) {
				assertIDs(t, listMatching(t, repo, domain.QueueStateReady, listTenant, tc.filter, size), tc.want)
			})
		}
	}
	assertIDs(t, listMatching(t, repo, domain.QueueStateReady, listOtherTenant, billing, 10), idsOf(theirs))
}

// TestListFiltersEveryState moves labeled tasks into each queue state and finds
// them there with the filter, next to a task without metadata.
func TestListFiltersEveryState(t *testing.T) {
	ctx := context.Background()
	repo := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	filter := map[string]string{"owner": "billing"}
	cmds := []domain.Command{domain.CmdGenerateMaster}
	claim := func() *domain.Task {
		task, ok, err := repo.Claim(ctx, "w", cmds, 60, 50, 3, listTenant)
		if err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		return task
	}
	for state, move := range map[domain.QueueState]func(task *domain.Task) error{
		domain.QueueStateDelayed: func(task *domain.Task) error {
			_, err := repo.Nack(ctx, task.ID, "w", listTenant, coretask.Nack{DelaySeconds: 3600}, coretask.Limits{})
			return err
		},
		domain.QueueStateDLQ: func(task *domain.Task) error {
			_, err := repo.Nack(ctx, task.ID, "w", listTenant, coretask.Nack{NotRetryable: true}, coretask.Limits{})
			return err
		},
		domain.QueueStateInProgress: func(*domain.Task) error { return nil },
	} {
		labeled := enqueueWith(t, repo, 5, filter, listTenant)
		enqueueWith(t, repo, 5, nil, listTenant)
		for range 2 {
			if err := move(claim()); err != nil {
				t.Fatalf("%s: %v", state, err)
			}
		}
		assertIDs(t, listMatching(t, repo, state, listTenant, filter, 1), idsOf(labeled))
		if all := listAll(t, repo, state, listTenant, 10); len(all) != 2 {
			t.Fatalf("%s holds %v, want both tasks", state, all)
		}
	}
}

// boundedLister lists with a bound of its own on the reads of a filter, and
// records how many each page used.
type boundedLister struct {
	list  func(state domain.QueueState, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error)
	bound int
	used  []int
	pages []*domain.TaskPage
}

func (b *boundedLister) ListTasks(_ context.Context, _ domain.Command, _ string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error) {
	reads := b.bound
	page, err := b.list(state, metadata, limit, cursor, &reads)
	b.used, b.pages = append(b.used, b.bound-reads), append(b.pages, page)
	return page, err
}

// TestFilteredListingReadsABoundedNumberOfTasks: a page ends when the filter
// has used up its reads. It may be short or empty and still have a cursor, and
// following the cursors visits every match once. Without a filter there is no
// such bound.
func TestFilteredListingReadsABoundedNumberOfTasks(t *testing.T) {
	const tasks, bound, shardCount = 40, 7, 4
	single := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	shards := make([]*TaskRepository, shardCount)
	for i := range shards {
		shards[i] = NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	}
	sharded := mustShardedTasks(shards)
	filter := map[string]string{"owner": "billing"}

	for name, tc := range map[string]struct {
		repo   repository.TaskRepository
		lister *boundedLister
		// extra is how many reads a page may add to the bound: each further
		// shard reads one entry to have a cursor of its own.
		extra int
	}{
		"one store": {single, &boundedLister{bound: bound, list: func(state domain.QueueState, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error) {
			return single.listTasks(domain.CmdGenerateMaster, listTenant, state, metadata, limit, cursor, reads)
		}}, 0},
		"sharded": {sharded, &boundedLister{bound: bound, list: func(state domain.QueueState, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error) {
			return sharded.listTasks(context.Background(), domain.CmdGenerateMaster, listTenant, state, metadata, limit, cursor, reads)
		}}, shardCount - 1},
	} {
		t.Run(name, func(t *testing.T) {
			want := map[string]bool{}
			for i := range tasks {
				// Two matches far apart, in different priorities.
				if i == 3 || i == 31 {
					want[enqueueWith(t, tc.repo, i%5, filter, listTenant).ID] = true
					continue
				}
				enqueueWith(t, tc.repo, i%5, nil, listTenant)
			}
			for _, limit := range []int{1, 10} {
				tc.lister.used, tc.lister.pages = nil, nil
				got := listMatching(t, tc.lister, domain.QueueStateReady, listTenant, filter, limit)
				if len(got) != len(want) || !want[got[0]] || !want[got[1]] {
					t.Fatalf("limit %d: found %v, want %v", limit, got, want)
				}
				total, empty := 0, 0
				for i, used := range tc.lister.used {
					if total += used; used > bound+tc.extra {
						t.Errorf("limit %d: page %d read %d tasks, want at most %d", limit, i, used, bound+tc.extra)
					}
					if len(tc.lister.pages[i].Tasks) == 0 && tc.lister.pages[i].NextCursor != "" {
						empty++
					}
				}
				if total != tasks || empty == 0 {
					t.Errorf("limit %d: %d reads for %d tasks and %d empty pages with a cursor; want every task read once and some empty pages", limit, total, tasks, empty)
				}
			}

			page, err := tc.lister.ListTasks(context.Background(), domain.CmdGenerateMaster, listTenant, domain.QueueStateReady, nil, tasks, "")
			if err != nil || len(page.Tasks) != tasks || page.NextCursor != "" {
				t.Fatalf("without a filter: %d tasks, cursor %q, %v; want all %d in one page", len(page.Tasks), page.NextCursor, err, tasks)
			}
		})
	}
}

// TestFilterReadsOnlyTheListedQueue: the keys of an old command can lie below
// the prefix of another queue, here even below the one of another tenant. A
// filtered listing of that queue shows none of those tasks, spends no read on
// them, and has no cursor because of them.
func TestFilterReadsOnlyTheListedQueue(t *testing.T) {
	ctx := context.Background()
	repo := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	filter := map[string]string{"owner": "billing"}
	deadLetter := func(id string, cmd domain.Command, tenant string) {
		t.Helper()
		if _, _, err := repo.EnqueueNamed(domain.WithTaskMetadata(ctx, filter), id, cmd, `{}`, 5, "", 1, time.Time{}, tenant); err != nil {
			t.Fatal(err)
		}
		if task, ok, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 1, tenant); err != nil || !ok || task.ID != id {
			t.Fatalf("claim of %s: %+v ok=%v err=%v", id, task, ok, err)
		}
		if _, err := repo.Nack(ctx, id, "w", tenant, coretask.Nack{NotRetryable: true}, coretask.Limits{}); err != nil {
			t.Fatal(err)
		}
	}
	const inside = domain.Command("generate_master/" + listTenant + "/dlq/old")
	deadLetter("a1", domain.CmdGenerateMaster, listTenant)
	for _, id := range []string{"b1", "b2", "b3"} {
		deadLetter(id, inside, listOtherTenant)
	}
	l := &boundedLister{bound: 1, list: func(state domain.QueueState, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error) {
		return repo.listTasks(domain.CmdGenerateMaster, listTenant, state, metadata, limit, cursor, reads)
	}}

	assertIDs(t, listMatching(t, l, domain.QueueStateDLQ, listTenant, filter, 10), []string{"a1"})
	if len(l.pages) != 1 {
		t.Errorf("%d pages for the one task of the queue: only tasks of another queue follow it", len(l.pages))
	}

	deadLetter("z1", domain.CmdGenerateMaster, listTenant)
	l.pages, l.used = nil, nil
	assertIDs(t, listMatching(t, l, domain.QueueStateDLQ, listTenant, filter, 10), []string{"a1", "z1"})
	if len(l.used) != 2 || l.used[0] != 1 || l.used[1] != 1 {
		t.Errorf("the pages read %v entries, want one of the queue each", l.used)
	}
	if want := base64.RawURLEncoding.EncodeToString(KeyDLQ(domain.CmdGenerateMaster, listTenant, "a1")); l.pages[0].NextCursor != want {
		t.Errorf("the cursor is %q, want the key of the last task that was read, %q", l.pages[0].NextCursor, want)
	}
}

// TestFilteredListingStopsAfter5000Tasks holds the exported listing to the
// bound the documentation gives, on one store and across shards. The entries
// have no task behind them, which costs the same read and matches nothing.
func TestFilteredListingStopsAfter5000Tasks(t *testing.T) {
	const entries = 6000
	for _, shardCount := range []int{1, 4} {
		shards := make([]*TaskRepository, shardCount)
		for i := range shards {
			db := openTestDB(t)
			shards[i] = NewTaskRepository(db, time.UTC, "fixed", 1, 5)
			b := db.Batch()
			for n := range entries / shardCount {
				if err := b.Set(KeyPending(domain.CmdGenerateMaster, listTenant, 5, uint64(n), fmt.Sprintf("gone-%d", n)), nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.CommitBatch(b); err != nil {
				t.Fatal(err)
			}
			_ = b.Close()
		}
		var repo repository.TaskRepository = shards[0]
		if shardCount > 1 {
			repo = mustShardedTasks(shards)
		}
		list := func(metadata map[string]string, cursor string) *domain.TaskPage {
			page, err := repo.ListTasks(context.Background(), domain.CmdGenerateMaster, listTenant, domain.QueueStateReady, metadata, 500, cursor)
			if err != nil || len(page.Tasks) != 0 {
				t.Fatalf("%d shards: page %+v, %v; want an empty one", shardCount, page, err)
			}
			return page
		}
		filter := map[string]string{"owner": "billing"}
		first := list(filter, "")
		if first.NextCursor == "" {
			t.Fatalf("%d shards: one request read all %d entries", shardCount, entries)
		}
		if second := list(filter, first.NextCursor); second.NextCursor != "" {
			t.Fatalf("%d shards: two requests read less than %d entries", shardCount, entries)
		}
		if all := list(nil, ""); all.NextCursor != "" {
			t.Fatalf("%d shards: a listing without a filter stopped early", shardCount)
		}
	}
}
