package services

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// batchStore notes how many creates each batch has that the store gets.
type batchStore struct {
	repository.TaskRepository
	batches []int
}

func (s *batchStore) EnqueueMany(creates []coretask.Create) []coretask.Created {
	s.batches = append(s.batches, len(creates))
	return s.TaskRepository.EnqueueMany(creates)
}

// bell is a notifier that notes the queues it is told about.
type bell struct{ rung []string }

func (b *bell) NotifyQueueReady(_ context.Context, cmd domain.Command, tenantID string) {
	b.rung = append(b.rung, tenantID+"/"+string(cmd))
}

// TestABatchGivesEveryCreateWhatCreateTaskGivesIt: the same task or error, the same news for
// the subscriptions, and a span that says the same. The store gets the creates that pass the
// checks, all of them at once.
func TestABatchGivesEveryCreateWhatCreateTaskGivesIt(t *testing.T) {
	recorded := spans.Record(t) // first: without it nothing reads the remote parent
	ctx := context.Background()
	remote := tracing.ContextWithRemoteParent(ctx, spans.TraceParent, spans.TraceState)
	creates := []coretask.Create{
		{Context: remote, Priority: 3, Webhook: "https://hooks.example.com/a", MaxAttempts: 7},
		{Context: ctx, TaskID: "named"},
		{Context: domain.WithTaskMetadata(domain.WithMaxDeferrals(ctx, 2), map[string]string{"owner": "billing"}), DeduplicationKey: "order"},
		{Context: remote, TaskID: "named"}, // the second of the batch
		{Context: ctx, IdempotencyKey: "a", DeduplicationKey: "b"},
		{Context: ctx, Webhook: "ftp://example.com"},
		{Context: ctx, Webhook: "http://127.0.0.1:9000/hook"},
		{Context: ctx, DelaySeconds: 60},
		{Context: remote, DelaySeconds: 3601},
		{Context: ctx, RunAt: limitsNow.Add(time.Minute), DelaySeconds: 5},
		{Context: domain.WithMaxDeferrals(ctx, -1)},
		{Context: domain.WithTaskMetadata(ctx, map[string]string{"": "no name"})},
		{Context: domain.WithConcurrency(ctx, "customer", 0)}, // which the cluster does not know yet
		{Context: ctx, IdempotencyKey: "once"},
		{Context: ctx, TenantID: "tenant-b", TaskID: "named"}, // of somebody else
		{Context: ctx},
	}
	refusedBefore := 7 // of these the store hears nothing
	for i := range creates {
		c := &creates[i]
		c.Command, c.Payload = domain.Command(fmt.Sprint("command-", i)), fmt.Sprintf(`{"n":%d}`, i)
		if c.TenantID == "" {
			c.TenantID = scopeTenantA
		}
	}

	// world is a service with a store of its own, and what it did.
	type world struct {
		SchedulerService
		store *batchStore
		bell  *bell
	}
	newWorld := func() world {
		w := world{store: &batchStore{TaskRepository: openPebbleStores(t).tasks}, bell: &bell{}}
		w.SchedulerService = NewSchedulerService(w.store, w.bell, nil, time.UTC, func() time.Time { return limitsNow }, 60, 50, 3, "fixed", 1, 900,
			WithLimits(limits.Limits{MaxDelaySeconds: 3600}), WithWebhookPolicy(denyPrivate(t)), WithConcurrencyKeys(func() error { return errors.New("not yet") }))
		return w
	}
	alone, together := newWorld(), newWorld()
	want := make([]coretask.Created, len(creates))
	for i, c := range creates {
		want[i].Task, want[i].Err = alone.CreateTask(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.DelaySeconds, c.TenantID)
	}
	wantSpans := createSpans(recorded)
	recorded.Reset()
	got := together.CreateTasks(creates)
	gotSpans := createSpans(recorded)

	if len(got) != len(creates) {
		t.Fatalf("%d outcomes for %d creates", len(got), len(creates))
	}
	refused := 0
	for i := range creates {
		if want[i].Err != nil {
			refused++
		}
		if fmt.Sprint(got[i].Err) != fmt.Sprint(want[i].Err) || domain.CodeOf(got[i].Err) != domain.CodeOf(want[i].Err) {
			t.Errorf("create %d: %v, and by itself %v", i, got[i].Err, want[i].Err)
		}
		if a, b := comparableTask(got[i].Task), comparableTask(want[i].Task); !reflect.DeepEqual(a, b) {
			t.Errorf("create %d: %+v, and by itself %+v", i, a, b)
		}
		if creates[i].Context == remote && got[i].Task != nil && got[i].Task.Command == creates[i].Command && got[i].Task.TraceParent != spans.TraceParent {
			t.Errorf("create %d has the trace %q", i, got[i].Task.TraceParent)
		}
		command := string(creates[i].Command)
		if gotSpans[command] != wantSpans[command] || gotSpans[command] == "" {
			t.Errorf("create %d has the span\n%s\nand by itself\n%s", i, gotSpans[command], wantSpans[command])
		}
		of := func(w world) *domain.QueueStats {
			stats, err := w.QueueStats(ctx, creates[i].Command, creates[i].TenantID)
			if err != nil {
				t.Fatal(err)
			}
			return stats
		}
		if a, b := of(together), of(alone); !reflect.DeepEqual(a, b) {
			t.Errorf("create %d leaves the queue %+v, and by itself %+v", i, a, b)
		}
	}
	if refused <= refusedBefore || refused == len(creates) {
		t.Errorf("%d of %d creates are refused, and the store hears of %d of them", refused, len(creates), refused-refusedBefore)
	}
	if !slices.Equal(together.store.batches, []int{len(creates) - refusedBefore}) {
		t.Errorf("the store got batches of %v creates, want one of %d", together.store.batches, len(creates)-refusedBefore)
	}
	if !slices.Equal(together.bell.rung, alone.bell.rung) || len(alone.bell.rung) == 0 {
		t.Errorf("the subscriptions hear of %v, and of %v where the creates come alone", together.bell.rung, alone.bell.rung)
	}
}

// comparableTask returns a task without what the server chose for it.
func comparableTask(task *domain.Task) domain.Task {
	if task == nil {
		return domain.Task{}
	}
	out := *task
	out.CreatedAt, out.UpdatedAt = time.Time{}, time.Time{}
	if out.TraceParent != spans.TraceParent {
		out.TraceParent = "a trace of its own"
	}
	if out.ID != "named" {
		out.ID = "any"
	}
	return out
}

// createSpans describes the span of each create, by its command, without the ID of its task.
func createSpans(recorded *tracetest.InMemoryExporter) map[string]string {
	out := map[string]string{}
	for _, span := range recorded.GetSpans() {
		if span.Name != "codeq.task.create" {
			continue
		}
		command, parts := "", []string{fmt.Sprint(span.Status, " below ", span.Parent.SpanID())}
		for _, attr := range span.Attributes {
			switch attr.Key {
			case "codeq.command":
				command = attr.Value.AsString()
			case "codeq.task_id":
				parts = append(parts, "with a task")
			default:
				parts = append(parts, fmt.Sprintf("%s=%s", attr.Key, attr.Value.String()))
			}
		}
		for _, event := range span.Events {
			parts = append(parts, fmt.Sprint(event.Name, event.Attributes))
		}
		out[command] += strings.Join(parts, " ")
	}
	return out
}

// TestABatchWithoutAValidCreateAsksTheStoreForNothing: and an empty one neither.
func TestABatchWithoutAValidCreateAsksTheStoreForNothing(t *testing.T) {
	_, svc := setupSchedulerTest(t)
	if got := svc.CreateTasks(nil); len(got) != 0 {
		t.Errorf("an empty batch has the outcomes %+v", got)
	}
	for i, created := range svc.CreateTasks([]coretask.Create{{Context: context.Background()}, {Context: context.Background()}}) {
		if !errors.Is(created.Err, errCommandRequired) || created.Task != nil {
			t.Errorf("create %d without a command: %+v", i, created)
		}
	}
}
