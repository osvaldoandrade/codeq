package pebble

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// policyFixture is a store of a cluster that enforces topic policies, with a
// catalog a test fills.
type policyFixture struct {
	*changeFixture
	topics *TopicStore
}

var serverPolicy = queuetopic.Policy{MaxAttempts: 5, RetentionSeconds: queuetopic.DefaultRetentionSeconds, DLQRetentionSeconds: queuetopic.DefaultDLQRetentionSeconds}

func newPolicyFixture(t *testing.T) *policyFixture {
	t.Helper()
	f := &policyFixture{changeFixture: newFinishFixture(t)}
	enforcePolicies(f.db)
	f.topics = NewTopicStore(f.db)
	f.db.SetTopicPolicyReader(f.topics)
	return f
}

// enforcePolicies opens the gate of topic policies on a store.
func enforcePolicies(db *DB) {
	db.SetPolicyDefaults(serverPolicy)
	db.SetPolicyEnforcement(func() bool { return true })
}

// topic stores the policy of a queue of countTenant. What the test leaves open
// allows everything.
func (f *policyFixture) topic(t *testing.T, name string, policy queuetopic.Policy) {
	t.Helper()
	if policy.PriorityTiers == nil {
		policy.PriorityTiers = []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	}
	if policy.MaxAttempts == 0 {
		policy.MaxAttempts = serverPolicy.MaxAttempts
	}
	storeTopic(t, f.topics, namedTopic(t, countTenant, name, policy))
}

// create creates a task as the scheduler does for a client that names the given
// maxAttempts, or none.
func (f *policyFixture) create(cmd domain.Command, priority, maxAttempts int) (*domain.Task, error) {
	ctx := context.Background()
	if maxAttempts == 0 {
		ctx, maxAttempts = coretask.WithServerAttempts(ctx), serverPolicy.MaxAttempts
	}
	return f.repo.Enqueue(ctx, cmd, `{}`, priority, "", maxAttempts, "", "", "", time.Time{}, countTenant)
}

// syncCommits makes db durable, as a topic for tasks with a deadline wants it.
func syncCommits(db *DB) { db.writer = walsync.NewWriter(db.db, true) }

func TestPolicyFor(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	db.SetPolicyDefaults(serverPolicy)
	enforced := false
	db.SetPolicyEnforcement(func() bool { return enforced })
	if got, err := db.policyFor(ctx, "events", "acme"); err != nil || got.hasTopic || got.MaxAttempts != 5 {
		t.Fatalf("without a catalog: %+v err=%v", got, err)
	}
	store := NewTopicStore(db)
	db.SetTopicPolicyReader(store)
	storeTopic(t, store, namedTopic(t, "acme", "events", queuetopic.Policy{PriorityTiers: []int{3}, MaxAttempts: 10}))
	storeTopic(t, store, namedTopic(t, "acme", "short", queuetopic.Policy{PriorityTiers: []int{3}, MaxAttempts: 1, RetentionSeconds: 60, DLQRetentionSeconds: 90}))
	syncCommits(db)
	storeTopic(t, store, namedTopic(t, "acme", "logs", queuetopic.Policy{PriorityTiers: []int{3}, MaxAttempts: 7, RetentionSeconds: 60, AbsoluteExpiry: true}))
	for _, tc := range []struct {
		tenant   string
		cmd      domain.Command
		hasTopic bool
		// what applies when policies are enforced, and before
		attempts, retention, dead int
		absolute                  bool
		attemptsBefore, before    int
		absoluteBefore            bool
	}{
		{"acme", "events", true, 10, 86400, 1209600, false, 5, 86400, false},
		{"acme", "acme.events", true, 10, 86400, 1209600, false, 5, 86400, false},
		{"acme", "short", true, 1, 60, 90, false, 5, 86400, false},
		{"acme", "logs", true, 7, 60, 1209600, true, 5, 60, true},
		{"acme", "ordinary", false, 5, 86400, 1209600, false, 5, 86400, false},
		{"acme", "acme.", false, 5, 86400, 1209600, false, 5, 86400, false},
		{"other", "events", false, 5, 86400, 1209600, false, 5, 86400, false},
		{"", "events", false, 5, 86400, 1209600, false, 5, 86400, false},
		// The same queues, whose keys are in lower case. The rules of absolute
		// expiry were never looked up for them.
		{"acme", "EVENTS", true, 10, 86400, 1209600, false, 5, 86400, false},
		{"acme", "acme.Short", true, 1, 60, 90, false, 5, 86400, false},
		{"acme", "LOGS", true, 7, 60, 1209600, false, 5, 86400, false},
	} {
		enforced = true
		got, err := db.policyFor(ctx, tc.cmd, tc.tenant)
		if err != nil || got.hasTopic != tc.hasTopic || got.MaxAttempts != tc.attempts || got.RetentionSeconds != tc.retention || got.DLQRetentionSeconds != tc.dead || got.AbsoluteExpiry != tc.absolute {
			t.Errorf("%s of %q, enforced: %+v err=%v", tc.cmd, tc.tenant, got, err)
		}
		enforced = false
		got, err = db.policyFor(ctx, tc.cmd, tc.tenant)
		if err != nil || got.PriorityTiers != nil || got.MaxAttempts != tc.attemptsBefore || got.RetentionSeconds != tc.before || got.AbsoluteExpiry != tc.absoluteBefore {
			t.Errorf("%s of %q, before: %+v err=%v", tc.cmd, tc.tenant, got, err)
		}
	}
}

func TestPolicyForReportsWhatTheCatalogCannotAnswer(t *testing.T) {
	db := openTestDB(t)
	fault := errors.New("read fault")
	db.SetTopicPolicyReader(expiryPolicyReader(func(context.Context, string, string) (queuetopic.Topic, error) { return queuetopic.Topic{}, fault }))
	if _, err := db.policyFor(context.Background(), "events", "acme"); !errors.Is(err, fault) {
		t.Fatalf("error = %v", err)
	}
	db.SetTopicPolicyReader(expiryPolicyReader(func(context.Context, string, string) (queuetopic.Topic, error) {
		return queuetopic.Topic{TenantID: "other", TopicName: "events"}, nil
	}))
	if _, err := db.policyFor(context.Background(), "events", "acme"); err == nil {
		t.Fatal("the topic of another tenant was taken for the policy")
	}
}

// TestMaxAttemptsOfTheTopicIsADefault: it applies to a task that names none,
// when the task is created and not later.
func TestMaxAttemptsOfTheTopicIsADefault(t *testing.T) {
	f := newPolicyFixture(t)
	f.topic(t, "render", queuetopic.Policy{MaxAttempts: 10})
	attempts := func(cmd domain.Command, own int) int {
		t.Helper()
		task, err := f.create(cmd, 0, own)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.stored(t, task.ID); got.MaxAttempts != task.MaxAttempts {
			t.Fatalf("answered %d attempts and stored %d", task.MaxAttempts, got.MaxAttempts)
		}
		return task.MaxAttempts
	}
	for _, tc := range []struct {
		cmd       domain.Command
		own, want int
	}{{"render", 0, 10}, {"RENDER", 0, 10}, {"render", 3, 3}, {"render", 50, 50}, {"other", 0, 5}, {"other", 7, 7}} {
		if got := attempts(tc.cmd, tc.own); got != tc.want {
			t.Errorf("%s with maxAttempts %d gets %d, want %d", tc.cmd, tc.own, got, tc.want)
		}
	}
	waiting, err := f.create("render", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.topic(t, "render", queuetopic.Policy{MaxAttempts: 2})
	if got := f.stored(t, waiting.ID).MaxAttempts; got != 10 {
		t.Errorf("a new policy rewrote a waiting task to %d attempts", got)
	}
	if got := attempts("render", 0); got != 2 {
		t.Errorf("a task after the change gets %d attempts, want 2", got)
	}
}

// TestPriorityTiersHoldForNewTasks: a refused create writes nothing, and one
// that leads to a task that exists is no new task.
func TestPriorityTiersHoldForNewTasks(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	enqueue := func(ctx context.Context, priority int, idempotency, dedupe, id string) (*domain.Task, error) {
		return f.repo.Enqueue(ctx, "render", `{}`, priority, "", 3, idempotency, dedupe, id, time.Time{}, countTenant)
	}
	type key struct{ idempotency, dedupe, id string }
	keys := []key{{idempotency: "order-1"}, {dedupe: "channel-7"}, {id: "render-1"}}
	first := map[key]string{}
	for _, k := range keys {
		task, err := enqueue(ctx, 7, k.idempotency, k.dedupe, k.id)
		if err != nil {
			t.Fatal(err)
		}
		first[k] = task.ID
	}
	f.topic(t, "render", queuetopic.Policy{PriorityTiers: []int{1, 3, 5}})
	before := storeContents(t, f.db)
	for _, priority := range []int{-1, 0, 2, 4, 6, 9, 10} {
		_, err := enqueue(ctx, priority, "", "", "")
		if !errors.Is(err, domain.ErrInvalidRequest) || !strings.Contains(err.Error(), "allows 1, 3, 5, not "+strconv.Itoa(priority)) {
			t.Errorf("priority %d: %v", priority, err)
		}
	}
	for k, want := range first {
		if again, err := enqueue(ctx, 7, k.idempotency, k.dedupe, k.id); err != nil || again.ID != want {
			t.Errorf("repeated create %+v: %+v, %v; want the task %s", k, again, err, want)
		}
	}
	if after := storeContents(t, f.db); len(after) != len(before) {
		t.Errorf("refused and repeated creates changed the store from %d to %d keys", len(before), len(after))
	}
	for _, priority := range []int{1, 3, 5} {
		if task, err := enqueue(ctx, priority, "", "", ""); err != nil || task.Priority != priority {
			t.Errorf("priority %d: %+v, %v", priority, task, err)
		}
	}
	// The slot of a schedule, whose priority was accepted before.
	if task, err := enqueue(coretask.WithAcceptedPriority(ctx), 7, "", "", ""); err != nil || task.Priority != 7 {
		t.Errorf("an accepted priority: %+v, %v", task, err)
	}
	for priority, want := range map[int]bool{3: true, 7: false} {
		if allowed, err := f.db.AllowsPriority(ctx, "render", countTenant, priority); err != nil || allowed != want {
			t.Errorf("priority %d allowed = %v, %v", priority, allowed, err)
		}
	}
}

// TestRequiresExpiryOfTheTopic: absolute expiry holds for the spelling of the
// command that the topic has, as when a task is created.
func TestRequiresExpiryOfTheTopic(t *testing.T) {
	f := newPolicyFixture(t)
	syncCommits(f.db)
	f.topic(t, "logs", queuetopic.Policy{AbsoluteExpiry: true, RetentionSeconds: 60})
	f.topic(t, "render", queuetopic.Policy{})
	for cmd, want := range map[domain.Command]bool{"logs": true, "LOGS": false, "render": false, "no-topic": false} {
		if got, err := f.db.RequiresExpiry(context.Background(), cmd, countTenant); err != nil || got != want {
			t.Errorf("%s requires an expiry: %v, %v; want %v", cmd, got, err, want)
		}
	}
}

// TestRetryOfTheQueue: the delay after an expired lease, whoever finds it, and
// after a nack with backoff follows the topic. A delay the worker chose does
// not.
func TestRetryOfTheQueue(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t) // the server's policy is a fixed second
	f.topic(t, "steep", queuetopic.Policy{Retry: &queuetopic.Retry{Policy: "exponential", BaseSeconds: 10, MaxSeconds: 60}})
	ways := map[string]func(task *domain.Task) error{
		"nack with backoff": func(task *domain.Task) error {
			_, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{Backoff: true}, coretask.Limits{})
			return err
		},
		"lease found by the reaper": func(task *domain.Task) error {
			f.expireNow(task.ID)
			return sweepIt.run(f.changeFixture, changed{id: task.ID, cmd: task.Command})
		},
		"lease found by a claim": func(task *domain.Task) error {
			f.expireNow(task.ID)
			return claimIt.run(f.changeFixture, changed{id: task.ID, cmd: task.Command})
		},
	}
	for name, end := range ways {
		for _, tc := range []struct {
			cmd  domain.Command
			want []int64
		}{{"steep", []int64{20, 40, 60}}, {"plain", []int64{1, 1, 1}}} {
			task, err := f.create(tc.cmd, 0, 9)
			if err != nil {
				t.Fatal(err)
			}
			for i, want := range tc.want {
				if claimed := f.claim(t, tc.cmd); claimed == nil || claimed.ID != task.ID {
					t.Fatalf("%s of %s: claim %d: %+v", name, tc.cmd, i+1, claimed)
				}
				start := f.repo.now().Unix()
				if err := end(task); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if due := f.visibleAt(t, task); due < start+want || due > f.repo.now().Unix()+want {
					t.Errorf("%s of %s: attempt %d waits %d seconds, want %d", name, tc.cmd, i+1, due-start, want)
				}
				f.skew += time.Hour
			}
			if err := f.repo.DeleteTask(ctx, task.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	task, err := f.create("steep", 0, 9)
	if err != nil {
		t.Fatal(err)
	}
	f.claim(t, "steep")
	if returned, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{DelaySeconds: 3}, coretask.Limits{}); err != nil || returned.DelaySeconds != 3 {
		t.Errorf("a nack with its own delay: %+v, %v", returned, err)
	}
}

// TestEveryRetryPolicyIsImplemented: the names a topic may use are the ones the
// backoff knows. An unknown one would quietly be the default there.
func TestEveryRetryPolicyIsImplemented(t *testing.T) {
	db := openTestDB(t)
	task := &domain.Task{Command: "render", TenantID: countTenant, Attempts: 3}
	for policy, span := range map[string][2]int{"fixed": {4, 4}, "linear": {12, 12}, "exponential": {32, 32}, "exp_equal_jitter": {16, 32}, "exp_full_jitter": {0, 32}} {
		retry := queuetopic.Retry{Policy: policy, BaseSeconds: 4, MaxSeconds: 1000}
		if _, err := queuetopic.New(countTenant, "render", queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, Retry: &retry}, testNow); err != nil {
			t.Errorf("a topic may not use %s: %v", policy, err)
		}
		low, high := 1<<30, 0
		for range 400 {
			delay, err := db.retryDelay(task, retry)
			if err != nil {
				t.Fatal(err)
			}
			low, high = min(low, delay), max(high, delay)
		}
		if low < span[0] || high > span[1] || span[0] == span[1] && low != high || policy == "exp_full_jitter" && low >= 16 {
			t.Errorf("%s gives delays from %d to %d, want %v", policy, low, high, span)
		}
	}
}
