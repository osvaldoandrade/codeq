package pebble

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	renderCmd    = domain.Command("render")
	renderDLQ    = domain.Command("render-dlq")
	routesMetric = "codeq_dead_letter_routes_total"
)

// copies returns the tasks that routing has added to a store.
func copies(t *testing.T, db *DB) []*domain.Task {
	t.Helper()
	var found []*domain.Task
	for key, body := range storeContents(t, db) {
		if !strings.HasPrefix(key, pTasks) {
			continue
		}
		task, decoded := decodeTask([]byte(body))
		if !decoded {
			t.Fatalf("%s does not decode", key)
		}
		if task.DeadLetter != nil {
			found = append(found, task)
		}
	}
	return found
}

// countDeadLetters counts the dead letters of one queue.
func countDeadLetters(t *testing.T, db *DB, cmd domain.Command) int {
	t.Helper()
	n := 0
	for key := range storeContents(t, db) {
		if strings.HasPrefix(key, queueBase(cmd, countTenant)+"/dlq/") {
			n++
		}
	}
	return n
}

// fail creates a task of a queue and dead-letters it.
func (f *policyFixture) fail(t *testing.T, cmd domain.Command) *domain.Task {
	t.Helper()
	task, err := f.create(cmd, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f.failHeld(t, f.claim(t, cmd), task.ID)
}

// failHeld dead-letters the task want, which a claim has just returned.
func (f *policyFixture) failHeld(t *testing.T, held *domain.Task, want string) *domain.Task {
	t.Helper()
	if held == nil || held.ID != want {
		t.Fatalf("claimed %+v, want %s", held, want)
	}
	if _, err := f.repo.Nack(context.Background(), held.ID, countWorker, countTenant, coretask.Nack{NotRetryable: true, Reason: failureText}, coretask.Limits{}); err != nil {
		t.Fatal(err)
	}
	dead := f.stored(t, held.ID)
	if dead.Status != domain.StatusFailed || !f.deadLettered(t, dead) {
		t.Fatalf("the task is %+v; want it dead-lettered in its own queue", dead)
	}
	return dead
}

// TestEveryDeadLetterIsCopied: whatever dead-letters a task adds one to the
// dead-letter topic of its queue, in the same commit, and the dead letter stays
// where it is. After a requeue it can fail and be copied again.
func TestEveryDeadLetterIsCopied(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	f.topic(t, "render", queuetopic.Policy{DeadLetterTopicRef: "render-dlq"})
	f.topic(t, "render-dlq", queuetopic.Policy{PriorityTiers: []int{4, 2, 7}, MaxAttempts: 9})
	labels := map[string]string{"command": "render", "outcome": "copied"}
	const parent, state = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "vendor=1"
	ctx = domain.WithTaskTraceContext(domain.WithTaskMetadata(ctx, map[string]string{"owner": "billing"}), parent, state)
	for name, tc := range f.failures(t) {
		t.Run(name, func(t *testing.T) {
			maxAttempts := 1
			if tc.retries {
				maxAttempts = 5
			}
			created, err := f.repo.Enqueue(ctx, renderCmd, `{"page":7}`, 5, "https://producer.example/done", maxAttempts, "", "", "", time.Time{}, countTenant)
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for run := 1; run <= 2; run++ {
				counted := counterOf(t, routesMetric, labels)
				letters, made := countDeadLetters(t, f.db, renderCmd), len(copies(t, f.db))
				f.db.onWrite = func() {
					if n, m := countDeadLetters(t, f.db, renderCmd)-letters, len(copies(t, f.db))-made; n != m {
						t.Errorf("a commit left %d dead letters and %d copies", n, m)
					}
				}
				tc.fail(f.claim(t, renderCmd))
				f.db.onWrite = nil

				dead := f.stored(t, created.ID)
				if dead.Status != domain.StatusFailed || !f.deadLettered(t, dead) || dead.DeadLetter != nil {
					t.Fatalf("the task is %+v; want it dead-lettered in its own queue", dead)
				}
				got := f.claim(t, renderDLQ)
				if got == nil || seen[got.ID] || got.ID == created.ID {
					t.Fatalf("run %d: the dead-letter topic has %+v, want a new task", run, got)
				}
				seen[got.ID] = true
				if got.Payload != created.Payload || got.TenantID != countTenant || got.Priority != 2 || got.MaxAttempts != 9 || got.Attempts != 1 || got.Webhook != "" || !got.CreatedAt.Equal(dead.UpdatedAt) {
					t.Errorf("the copy is %+v", got)
				}
				if !maps.Equal(got.Metadata, map[string]string{"owner": "billing"}) || got.TraceParent != parent || got.TraceState != state {
					t.Errorf("the copy has the metadata %v and the trace %q, %q", got.Metadata, got.TraceParent, got.TraceState)
				}
				origin := got.DeadLetter
				if origin.SourceCommand != renderCmd || origin.TaskID != created.ID || origin.Attempts != dead.Attempts || origin.Error != tc.failure || !origin.FailedAt.Equal(dead.UpdatedAt) || origin.Path != nil {
					t.Errorf("the copy comes from %+v, want %+v", origin, dead)
				}
				if f.claim(t, renderDLQ) != nil {
					t.Error("there is a second copy")
				}
				if n := counterOf(t, routesMetric, labels) - counted; n != 1 {
					t.Errorf("%s%v grew by %v, want 1", routesMetric, labels, n)
				}
				if _, err := f.repo.RequeueDLQTask(ctx, created.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.repo.DeleteTask(ctx, created.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
	checkFinishedIndex(t, f.db)
}

// TestACancelledTaskHasNoCopy: nobody wants to see a task that was withdrawn, so
// it goes to no dead-letter topic, whether it waited or its last delivery ended.
// Only what a worker reports as failed is a dead letter, also after the cancel.
func TestACancelledTaskHasNoCopy(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	f.topic(t, "render", queuetopic.Policy{DeadLetterTopicRef: "render-dlq"})
	f.topic(t, "render-dlq", queuetopic.Policy{})
	last := coretask.Limits{MaxAttempts: 1}
	for name, tc := range map[string]struct {
		end    func(t *testing.T, task *domain.Task)
		status domain.TaskStatus
	}{
		"nacked": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			if _, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{Reason: failureText}, last); err != nil {
				t.Fatal(err)
			}
		}, domain.StatusCancelled},
		"its lease ran out": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			f.expireLease(t, task)
			if _, err := f.reaper.sweepLeases(ctx); err != nil {
				t.Fatal(err)
			}
		}, domain.StatusCancelled},
		"its lease ran out, found by a claim": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			f.expireLease(t, task)
			f.claim(t, renderCmd)
		}, domain.StatusCancelled},
		"stopped by its worker": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusCancelled)
		}, domain.StatusCancelled},
		"failed by its worker": {func(t *testing.T, task *domain.Task) {
			t.Helper()
			finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusFailed)
		}, domain.StatusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			made := len(copies(t, f.db))
			task, err := f.create(renderCmd, 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			if held := f.claim(t, renderCmd); held == nil || held.ID != task.ID {
				t.Fatalf("claimed %+v, want %s", held, task.ID)
			}
			f.cancel(t, task, cancelReason)
			tc.end(t, task)
			want := 0
			if tc.status == domain.StatusFailed {
				want = 1
			}
			ended := f.stored(t, task.ID)
			if n := len(copies(t, f.db)) - made; ended.Status != tc.status || f.deadLettered(t, ended) != (want == 1) || n != want {
				t.Errorf("the task ended %s with %d copies, want %s with %d", ended.Status, n, tc.status, want)
			}
		})
	}
	t.Run("while it waits", func(t *testing.T) {
		made := len(copies(t, f.db))
		f.finishNew(t, renderCmd, domain.StatusCancelled, 0)
		if n := len(copies(t, f.db)) - made; n != 0 {
			t.Errorf("%d copies, want none", n)
		}
	})
	checkFinishedIndex(t, f.db)
}

// TestARefusedDeadLetterLeavesNoCopy: a leader that loses its term while it
// dead-letters a task leaves the task as it was. The next try makes one copy.
func TestARefusedDeadLetterLeavesNoCopy(t *testing.T) {
	f := newPolicyFixture(t)
	f.topic(t, "render", queuetopic.Policy{DeadLetterTopicRef: "render-dlq"})
	f.topic(t, "render-dlq", queuetopic.Policy{})
	repl := &logReplicator{leadershipFeed: newLeadershipFeed(t), db: f.db.Raw(), log: &replicatedLog{}}
	repl.lead(1)
	f.db.AttachReplicator(repl)
	held := f.claimNew(t, renderCmd)
	before := storeContents(t, f.db)
	f.db.onWrite = func() { repl.leading.Store(false) }
	if _, err := f.repo.Nack(context.Background(), held.ID, countWorker, countTenant, coretask.Nack{NotRetryable: true}, coretask.Limits{}); err == nil {
		t.Fatal("a commit without a leader was accepted")
	}
	f.db.onWrite = nil
	if !maps.Equal(storeContents(t, f.db), before) {
		t.Fatal("a refused commit changed the store")
	}
	repl.lead(2)
	if got := f.claim(t, renderDLQ); got != nil {
		t.Fatalf("the refused copy can be claimed: %+v", got)
	}
	f.failHeld(t, held, held.ID)
	if got := copies(t, f.db); len(got) != 1 || got[0].DeadLetter.TaskID != held.ID {
		t.Fatalf("the copies are %+v, want one", got)
	}
}

// TestTheDeadLetterTopicHasToExist: a reference takes effect while its topic is
// in the catalog of the tenant. A topic from before v0.7.0 had to name one, and
// most name a queue that nobody has set up.
func TestTheDeadLetterTopicHasToExist(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	step := func(name, outcome string, wantCopies int) {
		t.Helper()
		labels := map[string]string{"command": "render", "outcome": outcome}
		var counted float64
		if outcome != "" {
			counted = counterOf(t, routesMetric, labels)
		}
		made := len(copies(t, f.db))
		f.fail(t, renderCmd)
		if n := len(copies(t, f.db)) - made; n != wantCopies {
			t.Errorf("%s: %d copies, want %d", name, n, wantCopies)
		}
		if outcome != "" {
			if n := counterOf(t, routesMetric, labels) - counted; n != 1 {
				t.Errorf("%s: %s%v grew by %v, want 1", name, routesMetric, labels, n)
			}
		}
	}
	step("a queue without a topic", "", 0)
	f.topic(t, "render", queuetopic.Policy{})
	step("a topic that names none", "", 0)
	f.topic(t, "render", queuetopic.Policy{DeadLetterTopicRef: "render-dlq"})
	storeTopic(t, f.topics, namedTopic(t, "other", "render-dlq", queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1}))
	step("a topic that only another tenant has", "no_topic", 0)
	f.topic(t, "render-dlq", queuetopic.Policy{})
	step("once it is created", "copied", 1)
	if err := f.topics.Delete(ctx, countTenant, "render-dlq"); err != nil {
		t.Fatal(err)
	}
	step("after it is deleted", "no_topic", 0)
	syncCommits(f.db)
	f.topic(t, "render-dlq", queuetopic.Policy{RetentionSeconds: 60, AbsoluteExpiry: true})
	step("a topic for tasks with a deadline", "absolute_expiry", 0)
	if err := f.topics.Delete(ctx, countTenant, "render-dlq"); err != nil {
		t.Fatal(err)
	}
	f.topic(t, "render-dlq", queuetopic.Policy{})
	f.db.SetPolicyEnforcement(func() bool { return false })
	step("while the cluster has members that do not route", "", 0)
}

// TestAPayloadDoesNotOutliveItsDeadline: neither a task with a deadline nor a
// topic for such tasks has its dead letters copied, each by itself.
func TestAPayloadDoesNotOutliveItsDeadline(t *testing.T) {
	f := newPolicyFixture(t)
	syncCommits(f.db)
	f.topic(t, "render-dlq", queuetopic.Policy{})
	now := time.Now()
	deadline := now.Add(time.Hour)
	ordinary := queuetopic.Policy{DeadLetterTopicRef: "render-dlq"}
	absolute := queuetopic.Policy{DeadLetterTopicRef: "render-dlq", AbsoluteExpiry: true, RetentionSeconds: 3600}
	for _, tc := range []struct {
		name     string
		topic    queuetopic.Policy
		deadline *time.Time
		copied   bool
	}{
		{"an ordinary task", ordinary, nil, true},
		{"a task with a deadline", ordinary, &deadline, false},
		{"a task from before its topic had deadlines", absolute, nil, false},
		{"a task with a deadline and its topic", absolute, &deadline, false},
	} {
		f.topic(t, "render", tc.topic)
		b := f.db.Batch()
		route, err := f.db.stageRoute(b, &domain.Task{ID: "dead", Command: renderCmd, TenantID: countTenant, ExpiresAt: tc.deadline}, now)
		if err != nil || (route.copied != nil) != tc.copied || b.Empty() == tc.copied {
			t.Errorf("%s: route %+v, %v; want a copy: %v", tc.name, route, err, tc.copied)
		}
		_ = b.Close()
	}
}

// TestADeadLetterNeverGoesBack: PUT refuses a circle, but releases before v0.7.0
// stored some, and there a task passes each queue once at most.
func TestADeadLetterNeverGoesBack(t *testing.T) {
	f := newPolicyFixture(t)
	enforced := false
	f.db.SetPolicyEnforcement(func() bool { return enforced })
	for name, ref := range map[string]string{"orders": "orders-dlq", "orders-dlq": "orders", "a": "b", "b": "c", "c": "a"} {
		f.topic(t, name, queuetopic.Policy{DeadLetterTopicRef: ref})
	}
	enforced = true
	for _, tc := range []struct {
		first domain.Command
		way   []domain.Command
	}{
		{"orders", []domain.Command{"orders", "orders-dlq"}},
		{"orders-dlq", []domain.Command{"orders-dlq", "orders"}},
		{"a", []domain.Command{"a", "b", "c"}},
		{"c", []domain.Command{"c", "a", "b"}},
		{"ORDERS", []domain.Command{"ORDERS", "orders-dlq"}},
		{countTenant + ".b", []domain.Command{countTenant + ".b", countTenant + ".c", countTenant + ".a"}},
	} {
		last := tc.way[len(tc.way)-1]
		circles := map[string]string{"command": string(last), "outcome": "circle"}
		before := counterOf(t, routesMetric, circles)
		dead := f.fail(t, tc.first)
		for i, cmd := range tc.way[1:] {
			held := f.claim(t, cmd)
			if held == nil || held.DeadLetter == nil || held.DeadLetter.SourceCommand != tc.way[i] || held.DeadLetter.TaskID != dead.ID || !slices.Equal(held.DeadLetter.Path, tc.way[:i]) {
				t.Fatalf("from %s: %s has %+v (from %+v); want a copy of %s that came by %s", tc.first, cmd, held, held.DeadLetter, dead.ID, tc.way[:i])
			}
			dead = f.failHeld(t, held, held.ID)
		}
		if n := counterOf(t, routesMetric, circles) - before; n != 1 {
			t.Errorf("from %s: %s%v grew by %v, want 1", tc.first, routesMetric, circles, n)
		}
		for _, cmd := range tc.way {
			if held := f.claim(t, cmd); held != nil {
				t.Errorf("from %s: %s got the payload back: %+v", tc.first, cmd, held)
			}
		}
	}
}

// TestCopiesStayOnTheShardOfTheirDeadLetter, whose commit writes them, and
// every shard finds them there by their ID.
func TestCopiesStayOnTheShardOfTheirDeadLetter(t *testing.T) {
	ctx := context.Background()
	const shards, count = 5, 60
	taskShards, resultShards := make([]*TaskRepository, shards), make([]*ResultRepository, shards)
	var catalog *TopicStore
	for i := range taskShards {
		db := openTestDB(t)
		keepFinished(db)
		enforcePolicies(db)
		if i == 0 {
			catalog = NewTopicStore(db)
		}
		db.SetTopicPolicyReader(catalog)
		taskShards[i], resultShards[i] = NewTaskRepository(db, time.UTC, "fixed", 1, 5), NewResultRepository(db, time.UTC)
	}
	storeTopic(t, catalog, namedTopic(t, countTenant, "render", queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 3, DeadLetterTopicRef: "render-dlq"}))
	storeTopic(t, catalog, namedTopic(t, countTenant, "render-dlq", queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 3}))
	tasks, results := mustShardedTasks(taskShards), mustShardedResults(resultShards)
	sources := map[string]int{}
	for range count {
		task := leasedTask(t, tasks, renderCmd, countTenant)
		if _, err := results.Finish(ctx, submissionBy(scopeWorker, countTenant, task.ID, domain.StatusFailed)); err != nil {
			t.Fatal(err)
		}
		sources[task.ID] = tasks.shardOf(task.ID)
	}
	used := map[int]bool{}
	for i, shard := range taskShards {
		for _, made := range copies(t, shard.db) {
			source, known := sources[made.DeadLetter.TaskID]
			if !known || source != i || tasks.shardOf(made.ID) != i {
				t.Errorf("shard %d has the copy %s, whose ID belongs to %d, of a task of shard %d", i, made.ID, tasks.shardOf(made.ID), source)
			}
			if got := mustGet(t, tasks, made.ID); got.DeadLetter == nil || got.Command != renderDLQ {
				t.Errorf("the copy reads %+v", got)
			}
			delete(sources, made.DeadLetter.TaskID)
			used[i] = true
		}
	}
	if len(sources) != 0 || len(used) != shards {
		t.Errorf("%d dead letters have no copy, and %d of %d shards have any", len(sources), len(used), shards)
	}
	claimed, err := tasks.ClaimMany(ctx, scopeWorker, []domain.Command{renderDLQ}, 60, count+1, 50, 3, countTenant)
	if err != nil || len(claimed) != count {
		t.Errorf("claimed %d copies, %v; want %d", len(claimed), err, count)
	}
}

// TestTheIDOfACopyIsDerived from the dead letter and the moment it failed.
func TestTheIDOfACopyIsDerived(t *testing.T) {
	db := openTestDB(t)
	db.owns = func(id string) bool { return strings.HasSuffix(id, "7") }
	at := testNow
	id := db.routedID("task-1", at)
	if id != db.routedID("task-1", at) || !strings.HasSuffix(id, "7") {
		t.Errorf("the ID %s is not derived, or not of this shard", id)
	}
	if id == db.routedID("task-1", at.Add(time.Nanosecond)) || id == db.routedID("task-2", at) {
		t.Error("another failure has the same ID")
	}
}

// TestACopyWakesTheClaimThatWaitsForIt, like any new task.
func TestACopyWakesTheClaimThatWaitsForIt(t *testing.T) {
	f := newPolicyFixture(t)
	f.topic(t, "render", queuetopic.Policy{DeadLetterTopicRef: "render-dlq"})
	f.topic(t, "render-dlq", queuetopic.Policy{})
	sleeping, ok := f.repo.ClaimWaiter([]domain.Command{renderDLQ}, countTenant).(*claimWaiter)
	if !ok || !sleeping.sleep() {
		t.Fatal("setup: no claim sleeps")
	}
	f.fail(t, renderCmd)
	if !sleeping.woken() {
		t.Error("the claim that waits for the copy still sleeps")
	}
	closeAll([]*claimWaiter{sleeping})
}

// TestTheCallbackOfACopy: it is told of the queue once per copy, after the
// commit, on its own. A dead letter does not wait for it, and Close does.
func TestTheCallbackOfACopy(t *testing.T) {
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	f := &policyFixture{changeFixture: &changeFixture{countFixture: &countFixture{db: db, repo: NewTaskRepository(db, time.UTC, "fixed", 1, 5)}, t: t}}
	keepFinished(db)
	enforcePolicies(db)
	f.topics = NewTopicStore(db)
	db.SetTopicPolicyReader(f.topics)
	f.topic(t, "render", queuetopic.Policy{DeadLetterTopicRef: "render-dlq"})
	f.topic(t, "render-dlq", queuetopic.Policy{})

	entered, release, told := make(chan struct{}, 4), make(chan struct{}), make(chan string, 4)
	f.repo.SetRoutedCallback(func(cmd domain.Command, tenantID string) {
		entered <- struct{}{}
		<-release
		stats, err := f.repo.QueueStats(context.Background(), cmd, tenantID) // the store is open
		if err != nil || stats.Ready != 2 {
			t.Errorf("the callback finds %+v, %v; want the copies", stats, err)
		}
		told <- string(cmd) + " of " + tenantID
	})
	f.fail(t, renderCmd)
	f.fail(t, renderCmd)
	f.fail(t, "other")
	<-entered
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- db.Close() }()
	select {
	case <-closed:
		t.Fatal("Close did not wait for the callbacks")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	close(told)
	var got []string
	for queue := range told {
		got = append(got, queue)
	}
	if want := []string{"render-dlq of " + countTenant, "render-dlq of " + countTenant}; !slices.Equal(got, want) {
		t.Errorf("told of %q, want %q", got, want)
	}
}

// TestUnroutedDeadLettersAreInTheLog once an hour per topic, whichever shard
// they are in.
func TestUnroutedDeadLettersAreInTheLog(t *testing.T) {
	warnings, start := newTopicWarnings(), time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		topic string
		after time.Duration
		want  bool
	}{
		{"render", 0, true},
		{"render", 0, false},
		{"mail", time.Minute, true},
		{"render", 59 * time.Minute, false},
		{"render", time.Hour, true},
		{"mail", time.Hour, false},
		{"render", 119 * time.Minute, false},
		{"mail", 61 * time.Minute, true},
	} {
		if got := warnings.warns(topicName{tenant: countTenant, name: tc.topic}, start.Add(tc.after)); got != tc.want {
			t.Errorf("%s after %s: warns = %v, want %v", tc.topic, tc.after, got, tc.want)
		}
	}
	if warnings.warns(topicName{tenant: "other", name: "render"}, start.Add(2*time.Hour)); len(warnings.last) != 2 {
		t.Errorf("%d topics are remembered, want the one of %s and the last one of mail", len(warnings.last), "other")
	}

	var log bytes.Buffer
	standard := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(standard)
	first, second := newPolicyFixture(t), newPolicyFixture(t)
	first.topic(t, "render", queuetopic.Policy{DeadLetterTopicRef: "render-dlq"})
	second.db.SetTopicPolicyReader(first.topics)
	mustShardedTasks([]*TaskRepository{first.repo, second.repo})
	for _, f := range []*policyFixture{first, second, first} {
		f.fail(t, "RENDER")
	}
	if n := strings.Count(log.String(), "codeq_dead_letters_unrouted"); n != 1 {
		t.Errorf("%d warnings, want one: %s", n, log.String())
	}
	for _, want := range []string{"tenant=" + countTenant, "topic=render ", "deadLetterTopicRef=render-dlq", "the tenant has no topic with that name"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the warning does not say %q: %s", want, log.String())
		}
	}
}
