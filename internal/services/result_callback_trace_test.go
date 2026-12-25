package services

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestCallbacksContinueTheTraceOfTheirTask: whoever ends a task, its producer
// gets the callback in the trace it created the task in, and not in the one of
// the request that ended it.
func TestCallbacksContinueTheTraceOfTheirTask(t *testing.T) {
	type call struct{ parent, state string }
	calls := make(chan call, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		calls <- call{r.Header.Get("traceparent"), r.Header.Get("tracestate")}
	}))
	defer hook.Close()

	// The worker calls from a trace of its own.
	const workerTrace = "00-11111111111111111111111111111111-2222222222222222-01"
	worker := func() context.Context {
		return tracing.ContextWithRemoteParent(context.Background(), workerTrace, "")
	}
	type services struct {
		SchedulerService
		results ResultsService
	}
	done := domain.SubmitResultRequest{Status: domain.StatusCompleted, Result: map[string]any{"ok": true}, WorkerID: deliveryWorker, TenantID: deliveryTenant}
	ends := map[string]func(s services, task *domain.Task) error{
		"result": func(s services, task *domain.Task) error {
			_, err := s.results.Submit(worker(), task.ID, done)
			return err
		},
		"batch of results": func(s services, task *domain.Task) error {
			_, err := s.results.BatchSubmit(worker(), []domain.BatchSubmitItem{{TaskID: task.ID, SubmitResultRequest: done}})
			return err
		},
		"last nack": func(s services, task *domain.Task) error {
			_, err := s.NackTask(worker(), task.ID, deliveryWorker, deliveryTenant, coretask.Nack{})
			return err
		},
		"nack that is not retryable": func(s services, task *domain.Task) error {
			_, err := s.NackTask(worker(), task.ID, deliveryWorker, deliveryTenant, coretask.Nack{NotRetryable: true})
			return err
		},
	}
	for _, server := range []string{"without spans", "with spans"} {
		t.Run("server "+server, func(t *testing.T) {
			var recorded *tracetest.InMemoryExporter
			if server == "with spans" {
				recorded = spans.Record(t)
			} else {
				spans.Discard(t)
			}
			stores := openPebbleStores(t)
			callback := NewResultCallbackService(slog.Default(), "", 1, 1, 1, nil, ratelimit.Bucket{}, hook.Client())
			s := services{
				SchedulerService: NewSchedulerService(stores.tasks, nil, callback, time.UTC, time.Now, 60, 50, 5, "fixed", 1, 900),
				results:          NewResultsService(stores.results, &mockResultsUploader{}, callback, slog.Default(), time.Now, time.UTC),
			}
			for name, end := range ends {
				producer := tracing.ContextWithRemoteParent(context.Background(), spans.TraceParent, spans.TraceState)
				if _, err := s.CreateTask(producer, deliveryCommand, `{}`, 0, hook.URL, 1, "", "", "", time.Time{}, 0, deliveryTenant); err != nil {
					t.Fatalf("%s: create: %v", name, err)
				}
				task, ok, err := s.ClaimTask(context.Background(), deliveryWorker, []domain.Command{deliveryCommand}, 60, 0, deliveryTenant)
				if err != nil || !ok {
					t.Fatalf("%s: claim: %v %v", name, ok, err)
				}
				if err := end(s, task); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				var got call
				select {
				case got = <-calls:
				case <-time.After(wait.DefaultTimeout):
					t.Fatalf("%s: no callback", name)
				}
				if got.state != spans.TraceState || !strings.HasPrefix(got.parent, "00-"+spans.TraceID+"-") {
					t.Errorf("%s: the callback carries %q %q; want the trace of the producer", name, got.parent, got.state)
				}
				if recorded == nil && got.parent != spans.TraceParent {
					t.Errorf("%s: the callback carries %q, want the context of the producer as it was", name, got.parent)
				}
			}
			if recorded == nil {
				return
			}
			// The callback of a single result hangs below the span of its submit,
			// which hangs below the producer; the others hang below the producer.
			wait.Until(t, wait.DefaultTimeout, "the span of every callback", func() bool {
				return len(named(recorded, "codeq.webhook.task_result")) == len(ends)
			})
			submit := named(recorded, "codeq.task.submit_result")
			if len(submit) != 1 || submit[0].Parent.SpanID().String() != spans.SpanID {
				t.Fatalf("submit spans %+v, want one below the span of the producer", submit)
			}
			below := map[trace.SpanID]int{}
			for _, span := range named(recorded, "codeq.webhook.task_result") {
				below[span.Parent.SpanID()]++
			}
			if below[submit[0].SpanContext.SpanID()] != 1 || below[submit[0].Parent.SpanID()] != len(ends)-1 {
				t.Fatalf("callbacks by parent span: %v", below)
			}
		})
	}
}

// named returns the recorded spans called name in the trace of the producer.
func named(recorded *tracetest.InMemoryExporter, name string) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	for _, span := range spans.InTrace(recorded, spans.TraceID) {
		if span.Name == name {
			out = append(out, span)
		}
	}
	return out
}
