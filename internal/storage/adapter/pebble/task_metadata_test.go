package pebble

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The metadata and the trace context of a task (ADR 0017) are written once, by
// its create, and stay with the task whatever happens to it.

const (
	labelTraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	labelTraceState  = "vendor=value"
)

func labels() map[string]string { return map[string]string{"owner": "billing", "kind": "invoice"} }

// labeled is the context of a create with metadata and a trace context.
func labeled(metadata map[string]string) context.Context {
	return domain.WithTaskTraceContext(domain.WithTaskMetadata(context.Background(), metadata), labelTraceParent, labelTraceState)
}

func expectLabels(t *testing.T, task *domain.Task, when string) {
	t.Helper()
	if task == nil {
		t.Fatalf("%s: no task", when)
	}
	if !maps.Equal(task.Metadata, labels()) || task.TraceParent != labelTraceParent || task.TraceState != labelTraceState {
		t.Fatalf("%s: metadata %v, trace context %q %q; want what the task was created with", when, task.Metadata, task.TraceParent, task.TraceState)
	}
}

// TestMetadataAndTraceStayWithTheTask walks one task through every way a
// delivery ends, both requeues from the dead-letter queue and its completion.
func TestMetadataAndTraceStayWithTheTask(t *testing.T) {
	ctx := context.Background()
	f := newCountFixture(t)
	results := NewResultRepository(f.db, time.UTC)
	const cmd = domain.Command("labeled")
	created, err := f.repo.Enqueue(labeled(labels()), cmd, `{}`, 0, "", 50, "", "", "", time.Now().Add(time.Minute), countTenant)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	expectLabels(t, created, "created")
	expectLabels(t, f.stored(t, created.ID), "waiting for its first delivery")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	nack := func(nack coretask.Nack) func(*domain.Task) {
		return func(task *domain.Task) {
			_, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, nack, coretask.Limits{})
			must(err)
		}
	}
	steps := []struct {
		name string
		end  func(held *domain.Task)
	}{
		{"nack after a heartbeat and a progress report", func(held *domain.Task) {
			_, err := f.repo.Heartbeat(ctx, held.ID, countWorker, countTenant, 60)
			must(err)
			_, err = f.repo.Progress(ctx, held.ID, countWorker, countTenant, []byte(`{"pct":50}`))
			must(err)
			nack(coretask.Nack{})(held)
		}},
		{"nack with a delay", nack(coretask.Nack{DelaySeconds: 30})},
		{"defer", func(held *domain.Task) { f.deferTask(t, held, 0, coretask.Limits{}) }},
		{"defer with a delay", func(held *domain.Task) { f.deferTask(t, held, 30, coretask.Limits{}) }},
		{"claim that was taken back", func(held *domain.Task) {
			_, err := f.repo.Release(ctx, held, coretask.Limits{})
			must(err)
		}},
		{"lease expired, found by the reaper", func(held *domain.Task) {
			f.expireLease(t, held)
			_, err := f.reaper.sweepLeases(ctx)
			must(err)
		}},
		{"lease expired, found by a claim", func(held *domain.Task) {
			f.expireLease(t, held)
			f.claim(t, cmd)
		}},
		{"dead-lettered and requeued", func(held *domain.Task) {
			nack(coretask.Nack{NotRetryable: true})(held)
			expectLabels(t, f.stored(t, held.ID), "dead-lettered")
			requeued, err := f.repo.RequeueDLQTask(ctx, held.ID)
			must(err)
			expectLabels(t, requeued, "requeued")
		}},
		{"failed by its result and requeued with its queue", func(held *domain.Task) {
			finishAs(t, results, countWorker, countTenant, held.ID, domain.StatusFailed)
			out, err := f.repo.RequeueDLQ(ctx, cmd, countTenant, 10)
			if must(err); out.Requeued != 1 {
				t.Fatalf("requeued %d tasks, want 1", out.Requeued)
			}
		}},
	}
	claims := []func(*testing.T, domain.Command) *domain.Task{f.claim, f.claimMany}
	for i, step := range steps {
		f.skew += time.Hour // whatever the task waits for is over
		held := claims[i%len(claims)](t, cmd)
		expectLabels(t, held, "claimed before: "+step.name)
		step.end(held)
		expectLabels(t, f.stored(t, created.ID), "after: "+step.name)
	}
	f.skew += time.Hour
	finishAs(t, results, countWorker, countTenant, f.claim(t, cmd).ID, domain.StatusCompleted)
	if done := f.stored(t, created.ID); done.Status != domain.StatusCompleted {
		t.Fatalf("the task did not complete: %+v", done)
	}
	expectLabels(t, f.stored(t, created.ID), "completed")
}

// TestReplayedCreateKeepsTheFirstLabels: a create that resolves to a task that
// exists changes nothing about it, its metadata and its trace included.
func TestReplayedCreateKeepsTheFirstLabels(t *testing.T) {
	repo := mustShardedTasks([]*TaskRepository{newCountFixture(t).repo, newCountFixture(t).repo})
	for name, key := range map[string]struct{ idempotency, dedupe, id string }{
		"idempotency key":   {idempotency: "order-1"},
		"deduplication key": {dedupe: "sync-1"},
		"task ID":           {id: "job-1"},
	} {
		create := func(ctx context.Context) *domain.Task {
			task, err := repo.Enqueue(ctx, domain.Command("replayed"), `{}`, 0, "", 3, key.idempotency, key.dedupe, key.id, time.Time{}, countTenant)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return task
		}
		first := create(labeled(labels()))
		again := create(domain.WithTaskMetadata(context.Background(), map[string]string{"owner": "somebody else"}))
		if again.ID != first.ID {
			t.Fatalf("%s: the second create made task %s, want %s", name, again.ID, first.ID)
		}
		expectLabels(t, again, name)
	}
}

// taskBeforeMetadata is the task as v0.6.0 stores it: domain.Task without
// Metadata. A node of that release decodes and encodes this shape.
type taskBeforeMetadata struct {
	ID                string              `json:"id"`
	Command           domain.Command      `json:"command"`
	Payload           string              `json:"payload"`
	Priority          int                 `json:"priority,omitempty"`
	Webhook           string              `json:"webhook,omitempty"`
	TraceParent       string              `json:"traceParent,omitempty"`
	TraceState        string              `json:"traceState,omitempty"`
	Status            domain.TaskStatus   `json:"status"`
	LastKnownLocation domain.TaskLocation `json:"lastKnownLocation,omitempty"`
	WorkerID          string              `json:"workerId,omitempty"`
	LeaseUntil        string              `json:"leaseUntil,omitempty"`
	Attempts          int                 `json:"attempts,omitempty"`
	MaxAttempts       int                 `json:"maxAttempts,omitempty"`
	Deferrals         int                 `json:"deferrals,omitempty"`
	MaxDeferrals      int                 `json:"maxDeferrals,omitempty"`
	Error             string              `json:"error,omitempty"`
	ResultKey         string              `json:"resultKey,omitempty"`
	TenantID          string              `json:"tenantId,omitempty"`
	DeduplicationKey  string              `json:"deduplicationKey,omitempty"`
	CreatedAt         time.Time           `json:"createdAt"`
	UpdatedAt         time.Time           `json:"updatedAt"`
	ExpiresAt         *time.Time          `json:"expiresAt,omitempty"`
	Progress          json.RawMessage     `json:"progress,omitempty"`
}

// TestRollingUpgradeReadsTasksOfBothReleases: during a rolling upgrade a node
// that does not know metadata reads the tasks of one that does, and the other
// way round. It loses the metadata of a task it rewrites as the leader, and
// nothing else.
func TestRollingUpgradeReadsTasksOfBothReleases(t *testing.T) {
	ctx := context.Background()
	f := newCountFixture(t)
	const cmd = domain.Command("upgraded")
	if _, err := f.repo.Enqueue(domain.WithMaxDeferrals(labeled(labels()), 7), cmd, `{"n":1}`, 4, "https://hook.example/done", 9, "", "sync-1", "", time.Time{}, countTenant); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	f.deferTask(t, f.claim(t, cmd), 0, coretask.Limits{})
	held := f.claim(t, cmd)
	if _, err := f.repo.Progress(ctx, held.ID, countWorker, countTenant, []byte(`{"pct":50}`)); err != nil {
		t.Fatalf("progress: %v", err)
	}
	stored := f.stored(t, held.ID)
	expectLabels(t, stored, "stored by the new release")

	body, err := f.db.Get(KeyTask(held.ID))
	if err != nil {
		t.Fatalf("read the body: %v", err)
	}
	var old taskBeforeMetadata
	if err := sonic.Unmarshal(body, &old); err != nil {
		t.Fatalf("the old release cannot read the body: %v", err)
	}
	rewritten, err := sonic.Marshal(old)
	if err != nil {
		t.Fatalf("encode as the old release: %v", err)
	}
	if err := f.db.Set(KeyTask(held.ID), rewritten); err != nil {
		t.Fatalf("write as the old release: %v", err)
	}

	want := *stored
	want.Metadata = nil
	if got := f.stored(t, held.ID); !reflect.DeepEqual(got, &want) {
		t.Fatalf("after the old release wrote the task it is\n%+v\nwant it without metadata and otherwise as it was\n%+v", got, &want)
	}
	// The new release goes on with it.
	if _, err := f.repo.Nack(ctx, held.ID, countWorker, countTenant, coretask.Nack{}, coretask.Limits{}); err != nil {
		t.Fatalf("nack: %v", err)
	}
	if again := f.claim(t, cmd); again == nil || again.ID != held.ID || again.Attempts != 2 || again.TraceParent != labelTraceParent {
		t.Fatalf("claimed %+v; want the task on its second attempt with its trace", again)
	}
}
