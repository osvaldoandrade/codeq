package pebble

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// finishedStore is a store, or several shards, whose tasks a test finishes at
// times of its choice.
type finishedStore struct {
	t      *testing.T
	repo   repository.TaskRepository
	shards []*TaskRepository
	of     func(id string) *TaskRepository
}

func newFinishedStore(t *testing.T, shards, doneScan int) *finishedStore {
	t.Helper()
	s := &finishedStore{t: t}
	for range shards {
		db := openTestDB(t)
		keepFinished(db)
		repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
		repo.doneScan = doneScan
		s.shards = append(s.shards, repo)
	}
	s.repo, s.of = s.shards[0], func(string) *TaskRepository { return s.shards[0] }
	if shards > 1 {
		sharded := mustShardedTasks(s.shards)
		s.repo, s.of = sharded, func(id string) *TaskRepository { return s.shards[sharded.shardOf(id)] }
	}
	return s
}

// finish creates a task and ends it at the given time, as stageFinish does for
// everybody.
func (s *finishedStore) finish(cmd domain.Command, tenant string, status domain.TaskStatus, at time.Time) *domain.Task {
	s.t.Helper()
	return s.finishWith(context.Background(), cmd, tenant, status, at)
}

// finishWith is finish for a create that carries something in ctx.
func (s *finishedStore) finishWith(ctx context.Context, cmd domain.Command, tenant string, status domain.TaskStatus, at time.Time) *domain.Task {
	s.t.Helper()
	task, err := s.repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, "", "", "", time.Time{}, tenant)
	if err != nil {
		s.t.Fatal(err)
	}
	shard := s.of(task.ID)
	claimed, ok, err := shard.Claim(context.Background(), "w", []domain.Command{cmd}, 60, 50, 3, tenant)
	if err != nil || !ok || claimed.ID != task.ID {
		s.t.Fatalf("claim: %+v, %v, %v", claimed, ok, err)
	}
	b := shard.db.Batch()
	defer b.Close()
	if _, err := shard.db.stageFinish(b, claimed, status, "", coretask.EndAttempt(claimed, domain.AttemptCompleted, ""), at); err != nil {
		s.t.Fatal(err)
	}
	if err := shard.db.CommitBatch(b); err != nil {
		s.t.Fatal(err)
	}
	return claimed
}

// pages returns what a client sees that follows the cursors to the end, and in
// how many pages.
func (s *finishedStore) pages(cmd domain.Command, tenant string, state domain.QueueState, size int) (ids []string, pages int) {
	s.t.Helper()
	for cursor := ""; ; {
		page, err := s.repo.ListTasks(context.Background(), cmd, tenant, state, nil, size, cursor)
		if err != nil {
			s.t.Fatalf("list: %v", err)
		}
		if pages++; len(page.Tasks) > size || page.Tasks == nil || pages > 10_000 {
			s.t.Fatalf("page %d has %d tasks, nil=%v, limit %d", pages, len(page.Tasks), page.Tasks == nil, size)
		}
		for _, task := range page.Tasks {
			ids = append(ids, task.ID)
		}
		if page.NextCursor == "" {
			return ids, pages
		}
		if page.NextCursor == cursor {
			s.t.Fatalf("page %d leads back to itself", pages)
		}
		cursor = page.NextCursor
	}
}

// TestFinishedTasksAreListedNewestFirst compares listings with a plain sort, on
// one store and on several shards, for every page size, also when a page may
// look at few entries only.
func TestFinishedTasksAreListedNewestFirst(t *testing.T) {
	type queue struct {
		cmd    domain.Command
		tenant string
	}
	queues := []queue{{"render", "tenant-a"}, {"render", "tenant-b"}, {"render-2", "tenant-a"}, {"render", ""}}
	statuses := map[domain.QueueState]domain.TaskStatus{
		domain.QueueStateCompleted: domain.StatusCompleted, domain.QueueStateFailed: domain.StatusFailed, domain.QueueStateCancelled: domain.StatusCancelled,
	}
	for _, shards := range []int{1, 4} {
		for _, doneScan := range []int{maxDoneScan, 3} {
			t.Run(fmt.Sprintf("%d shards, %d entries a page", shards, doneScan), func(t *testing.T) {
				random := rand.New(rand.NewPCG(20, uint64(shards))) // #nosec G404 -- a repeatable test
				s := newFinishedStore(t, shards, doneScan)
				base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
				all := map[queue][]*domain.Task{}
				for range 160 {
					q := queues[random.IntN(len(queues))]
					status := domain.StatusCompleted
					if random.IntN(5) == 0 {
						status = domain.StatusFailed
					}
					// Few seconds, so many tasks share one.
					at := base.Add(time.Duration(random.IntN(20))*time.Second + time.Duration(random.IntN(1000))*time.Millisecond)
					all[q] = append(all[q], s.finish(q.cmd, q.tenant, status, at))
				}
				for _, q := range queues {
					for state, status := range statuses {
						var want []*domain.Task
						for _, task := range all[q] {
							if task.Status == status {
								want = append(want, task)
							}
						}
						slices.SortFunc(want, func(a, b *domain.Task) int {
							return cmp.Or(cmp.Compare(b.FinishedAt.Unix(), a.FinishedAt.Unix()), cmp.Compare(b.ID, a.ID))
						})
						for _, size := range []int{1, 2, 3, 7, 100} {
							got, pages := s.pages(q.cmd, q.tenant, state, size)
							if !slices.Equal(got, idsOf(want...)) {
								t.Fatalf("%s of %s/%q in pages of %d:\n  got %q\n want %q", state, q.cmd, q.tenant, size, got, idsOf(want...))
							}
							if doneScan == maxDoneScan && pages > len(want)/size+1 {
								t.Errorf("%s of %s/%q: %d pages of %d for %d tasks", state, q.cmd, q.tenant, pages, size, len(want))
							}
							// A page of one store looks at doneScan entries, whatever they are.
							if least := len(all[q]) / doneScan; shards == 1 && pages < least {
								t.Errorf("%s of %s/%q: %d pages for %d entries, at least %d were expected", state, q.cmd, q.tenant, pages, len(all[q]), least)
							}
						}
					}
				}
			})
		}
	}
}

// listWithin lists with the reads that a filter has left.
func (s *finishedStore) listWithin(state domain.QueueState, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error) {
	if sharded, ok := s.repo.(*ShardedTaskRepository); ok {
		return sharded.listTasks(context.Background(), domain.CmdGenerateMaster, listTenant, state, metadata, limit, cursor, reads)
	}
	return s.shards[0].listTasks(domain.CmdGenerateMaster, listTenant, state, metadata, limit, cursor, reads)
}

// TestFinishedTasksAreFilteredByMetadata: a filter keeps the order and finds
// every match once, also when its reads are used up before a page is full. The
// shards together read no more than one store does.
func TestFinishedTasksAreFilteredByMetadata(t *testing.T) {
	const tasks, bound = 60, 8
	filter := map[string]string{"owner": "billing"}
	for _, shards := range []int{1, 4} {
		s := newFinishedStore(t, shards, maxDoneScan)
		base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		var completed, want []string
		for i := range tasks {
			ctx, status := context.Background(), domain.StatusCompleted
			if i%7 == 0 {
				ctx = domain.WithTaskMetadata(ctx, filter)
			}
			if i%3 == 0 {
				status = domain.StatusFailed
			}
			task := s.finishWith(ctx, domain.CmdGenerateMaster, listTenant, status, base.Add(time.Duration(i)*time.Second))
			if status == domain.StatusCompleted {
				completed = append([]string{task.ID}, completed...)
				if i%7 == 0 {
					want = append([]string{task.ID}, want...)
				}
			}
		}
		for _, limit := range []int{1, 2, 100} {
			assertIDs(t, listMatching(t, s.repo, domain.QueueStateCompleted, listTenant, filter, limit), want)
			l := &boundedLister{bound: bound, list: s.listWithin}
			assertIDs(t, listMatching(t, l, domain.QueueStateCompleted, listTenant, filter, limit), want)
			total := 0
			for i, used := range l.used {
				if total += used; used > bound {
					t.Errorf("%d shards, limit %d: page %d read %d tasks, want at most %d", shards, limit, i, used, bound)
				}
			}
			// The shards of a page do not get equally far, and the next page
			// reads again what lies behind the slowest one.
			if total < len(completed) || shards == 1 && total != len(completed) {
				t.Errorf("%d shards, limit %d: %d reads for %d completed tasks", shards, limit, total, len(completed))
			}
			if !slices.ContainsFunc(l.pages, func(page *domain.TaskPage) bool { return len(page.Tasks) == 0 && page.NextCursor != "" }) {
				t.Errorf("%d shards, limit %d: none of the %d pages is empty; want some that end because of the reads", shards, limit, len(l.pages))
			}
		}
		l := &boundedLister{bound: 1, list: s.listWithin}
		assertIDs(t, listAll(t, l, domain.QueueStateCompleted, listTenant, tasks), completed)
		if len(l.pages) != 1 {
			t.Errorf("%d shards: %d pages without a filter, want one", shards, len(l.pages))
		}
	}
}

// TestAListingGoesOnBelowItsCursor: tasks that finish while somebody pages
// neither appear nor push others onto a second page.
func TestAListingGoesOnBelowItsCursor(t *testing.T) {
	for _, shards := range []int{1, 3} {
		s := newFinishedStore(t, shards, maxDoneScan)
		base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		var want []string
		for i := range 9 {
			want = append([]string{s.finish("render", listTenant, domain.StatusCompleted, base.Add(time.Duration(i)*time.Second)).ID}, want...)
		}
		var got []string
		for cursor, more := "", true; more; more = cursor != "" {
			page, err := s.repo.ListTasks(context.Background(), "render", listTenant, domain.QueueStateCompleted, nil, 2, cursor)
			if err != nil {
				t.Fatal(err)
			}
			got, cursor = append(got, idsOf(page.Tasks...)...), page.NextCursor
			s.finish("render", listTenant, domain.StatusCompleted, base.Add(time.Hour))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%d shards: listed %q, want %q", shards, got, want)
		}
	}
}

func TestFinishedListingRejectsForeignCursors(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	for _, shards := range []int{1, 3} {
		s := newFinishedStore(t, shards, maxDoneScan)
		for range 3 {
			s.finish("render", listTenant, domain.StatusCompleted, now)
		}
		theirs := s.finish("render", listOtherTenant, domain.StatusCompleted, now)
		page, err := s.repo.ListTasks(ctx, "render", listTenant, domain.QueueStateCompleted, nil, 1, "")
		if err != nil || page.NextCursor == "" {
			t.Fatalf("first page: %+v, %v", page, err)
		}
		for name, tc := range map[string]struct {
			tenant string
			cmd    domain.Command
			cursor string
		}{
			"another tenant":           {listOtherTenant, "render", page.NextCursor},
			"another command":          {listTenant, "render-2", page.NextCursor},
			"the entry of a neighbor":  {listTenant, "render", base64.RawURLEncoding.EncodeToString(doneKey(theirs))},
			"not base64":               {listTenant, "render", "%%%"},
			"an entry of another kind": {listTenant, "render", base64.RawURLEncoding.EncodeToString(KeyDLQ("render", listTenant, "x"))},
		} {
			if _, err := s.repo.ListTasks(ctx, tc.cmd, tc.tenant, domain.QueueStateCompleted, nil, 10, tc.cursor); !errors.Is(err, domain.ErrInvalidCursor) {
				t.Errorf("%d shards, %s: %v, want ErrInvalidCursor", shards, name, err)
			}
		}
		// The states of one queue share the index, so its cursors do too.
		if _, err := s.repo.ListTasks(ctx, "render", listTenant, domain.QueueStateFailed, nil, 10, page.NextCursor); err != nil {
			t.Errorf("%d shards: %v", shards, err)
		}
	}
}

// TestFinishedListingSkipsWhatIsNotTheTasksOwn: an entry without a task, one
// under a time at which its task did not finish, and those of an old command of
// another tenant that lie below the prefix of the queue.
func TestFinishedListingSkipsWhatIsNotTheTasksOwn(t *testing.T) {
	s := newFinishedStore(t, 1, maxDoneScan)
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	task := s.finish("render", listTenant, domain.StatusCompleted, at)
	for _, name := range []string{"c", string(be8(1))} {
		s.finish(domain.Command("render/"+listTenant+segDone+name), "other", domain.StatusCompleted, at)
	}
	db := s.shards[0].db
	for _, key := range [][]byte{KeyDone("render", listTenant, unixSeconds(at), "gone"), KeyDone("render", listTenant, unixSeconds(at)+5, task.ID)} {
		if err := db.Raw().Set(key, []byte(domain.StatusCompleted), pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := s.pages("render", listTenant, domain.QueueStateCompleted, 10); !slices.Equal(got, []string{task.ID}) {
		t.Fatalf("listed %q, want %q once", got, task.ID)
	}
	reads := 10
	_, err := s.shards[0].listTasks("render", listTenant, domain.QueueStateCompleted, map[string]string{"owner": "billing"}, 10, "", &reads)
	if err != nil || reads != 7 {
		t.Fatalf("a filter spent %d reads on the three entries of the queue, %v", 10-reads, err)
	}
}

// TestAListingTellsNothingOfAnotherQueue: the name of an old command can look
// like the time at which a task finished. Its tasks, of another tenant here, lie
// among those of the listed queue then. Neither a page nor a cursor has anything
// of them, no page ends because of them, and the listing reaches its end.
func TestAListingTellsNothingOfAnotherQueue(t *testing.T) {
	const cmd, noTasks = domain.Command("render"), "tenant-c"
	base := time.Unix(0x6b2e3000, 0) // the bytes of the times below are text
	inside := func(tenant string, at uint64) domain.Command {
		return domain.Command(string(cmd) + "/" + tenant + segDone + string(be8(at)))
	}
	for _, shards := range []int{1, 3} {
		s := newFinishedStore(t, shards, 2) // a page looks at two entries
		want := map[domain.QueueState][]string{domain.QueueStateCancelled: nil}
		for i := range 6 {
			state := domain.QueueStateCompleted
			if i%3 == 2 {
				state = domain.QueueStateFailed
			}
			status, _ := state.FinishedStatus()
			task := s.finish(cmd, listTenant, status, base.Add(time.Duration(i)*10*time.Second))
			want[state] = append([]string{task.ID}, want[state]...)
		}
		// Before all tasks of the queue, between two of them, and behind them.
		others := []domain.Command{inside(listTenant, 1), inside(listTenant, unixSeconds(base)+25), inside(listTenant, unixSeconds(base)+1024), inside(noTasks, 1)}
		for _, other := range others {
			for i := range 5 {
				s.finish(other, listOtherTenant, domain.StatusCompleted, base.Add(time.Duration(i)*time.Second))
			}
		}
		for state, ids := range want {
			for _, size := range []int{1, 2, 100} {
				got := []string{}
				for cursor, more := "", true; more; more = cursor != "" {
					page, err := s.repo.ListTasks(context.Background(), cmd, listTenant, state, nil, size, cursor)
					if err != nil {
						t.Fatal(err)
					}
					got, cursor = append(got, idsOf(page.Tasks...)...), page.NextCursor
					key := []byte(cursorKey(cursor))
					if _, own := s.shards[0].db.entriesOf(cmd, listTenant, queuekey.Finished).find(key); cursor != "" && !own {
						t.Fatalf("%d shards: a cursor of %s is %q", shards, state, key)
					}
				}
				assertIDs(t, got, ids)
			}
		}
		if ids, pages := s.pages(cmd, noTasks, domain.QueueStateCompleted, 1); len(ids) != 0 || pages != 1 {
			t.Errorf("%d shards: a queue without tasks lists %q on %d pages", shards, ids, pages)
		}
	}
}

// TestWalksStepOverFinishedTasks: whoever looks through all queues for work
// finds it between any number of finished tasks, without reading them.
func TestWalksStepOverFinishedTasks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	keepFinished(db)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	const finished = 500
	// Releases before v0.6.0 accepted names with a slash. The keys of the last
	// one lie below the prefix of the finished tasks of the first.
	commands := []domain.Command{"render", "x/done", "a/done/b", "render/" + listTenant + "/done/c"}
	ready := map[domain.Command]string{}
	want := map[string]any{}
	for _, cmd := range commands {
		held, err := repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, "", "", "", time.Time{}, listTenant)
		if err != nil {
			t.Fatal(err)
		}
		if claimed, ok, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 600, 50, 3, listTenant); err != nil || !ok || claimed.ID != held.ID {
			t.Fatalf("claim: %+v %v %v", claimed, ok, err)
		}
		if _, err := repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, "", "", "", time.Now().Add(time.Hour), listTenant); err != nil {
			t.Fatal(err)
		}
		waiting, err := repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, "", "", "", time.Time{}, listTenant)
		if err != nil {
			t.Fatal(err)
		}
		ready[cmd] = waiting.ID
		label := "codeq:q:" + string(cmd) + ":" + listTenant
		want[label+":pending:0"], want[label+":inprog"], want[label+":delayed"] = int64(1), int64(1), int64(1)
		b := db.Raw().NewBatch()
		for i := range finished {
			if err := b.Set(KeyDone(cmd, listTenant, uint64(i), fmt.Sprintf("done-%d", i)), []byte(domain.StatusCompleted), nil); err != nil {
				t.Fatal(err)
			}
		}
		// No name begins with zero bytes. These entries lie between the
		// finished tasks and show a walk that reads those one by one.
		between := domain.Command(string(cmd) + "/" + listTenant + segDone + string(be8(finished/2)))
		leased, err := json.Marshal(domain.Task{Command: between, TenantID: "x", WorkerID: "w", LeaseUntil: time.Now().Add(time.Hour).Format(time.RFC3339)})
		if err != nil {
			t.Fatal(err)
		}
		id := "between-" + held.ID
		if err := errors.Join(b.Set(KeyPending(between, "x", 0, 1<<30, id), nil, nil), b.Set(KeyDelayed(between, "x", 1, id), nil, nil),
			b.Set(KeyInprog(between, "x", id), nil, nil), b.Set(KeyTask(id), leased, nil)); err != nil {
			t.Fatal(err)
		}
		if err := b.Commit(pebbledb.Sync); err != nil {
			t.Fatal(err)
		}
	}
	seq := db.seq.Load()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if db, err = Open(Options{Path: dir}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := db.seq.Load(); got != seq {
		t.Errorf("the sequence goes on from %d, want %d", got, seq)
	}
	repo = NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	if db.Leases.Len() != len(commands) {
		t.Errorf("%d leases were found again, want %d", db.Leases.Len(), len(commands))
	}
	if counted := db.waiting.queues(); len(counted) != len(commands) {
		t.Errorf("tasks wait in %d queues, want %d: %+v", len(counted), len(commands), counted)
	}
	if queues, err := repo.AdminQueues(ctx, listTenant); err != nil || !maps.Equal(queues, want) {
		t.Errorf("the queues of the tenant are %v, %v; want %v", queues, err, want)
	}
	if queues, err := repo.AdminQueuesAllTenants(ctx); err != nil || !maps.Equal(queues, want) {
		t.Errorf("the queues are %v, %v; want %v", queues, err, want)
	}
	sameCounts(t, repo, want, domain.QueueQuery{TenantID: listTenant})
	sameCounts(t, repo, want, domain.QueueQuery{AllTenants: true})
	if old, err := db.oldCommands(); err != nil || !slices.Equal(old, slices.Sorted(slices.Values(commands[1:]))) {
		t.Errorf("the old commands are %q, %v; want %q", old, err, commands[1:])
	}
	for _, cmd := range commands {
		if n, want := db.waiting.of(cmd, listTenant), (WaitingCount{Ready: 1, Delayed: 1}); n != want {
			t.Errorf("%s: %+v were counted, want %+v", cmd, n, want)
		}
		claimed, ok, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, listTenant)
		if err != nil || !ok || claimed.ID != ready[cmd] {
			t.Errorf("%s: claimed %+v, %v, %v; want %s", cmd, claimed, ok, err, ready[cmd])
		}
	}
}
