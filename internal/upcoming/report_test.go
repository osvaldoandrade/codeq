package upcoming

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// counts reads codeq_upcoming_refusal_total by kind. A kind without a series
// is absent from the result.
func counts(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	got := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "codeq_upcoming_refusal_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := metric.GetLabel()
			if len(labels) != 1 || labels[0].GetName() != "kind" {
				t.Fatalf("labels %v, want kind alone", labels)
			}
			got[labels[0].GetValue()] = metric.GetCounter().GetValue()
		}
	}
	return got
}

// lines decodes the JSON log lines in buf.
func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, raw := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(raw) == 0 {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal(raw, &line); err != nil {
			t.Fatalf("log line %s: %v", raw, err)
		}
		out = append(out, line)
	}
	return out
}

// newTenant is a tenant no other test, and no other run of this one, uses: the
// limiter of the process remembers a tenant for a minute.
func newTenant() string { return "tenant-" + strconv.FormatInt(time.Now().UnixNano(), 36) }

func TestEveryKindIsExportedFromTheStart(t *testing.T) {
	got := counts(t)
	for _, kind := range []string{"body", "batch", "delay", "lease", "command"} {
		if _, ok := got[kind]; !ok {
			t.Errorf("no series for kind %q before its first refusal; have %v", kind, got)
		}
	}
	if len(got) != 5 {
		t.Errorf("series %v, want the five kinds", got)
	}
}

func TestReportCountsEveryRefusalAndLogsOnePerTenantAndKind(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	tenant, other := newTenant(), newTenant()+"-other"
	before := counts(t)

	for range 3 {
		Report(logger, "/v1/codeq/tasks", tenant, LeaseTooLong(10), CommandInvalid("reports/daily"), Refusal{})
	}
	Report(logger, "grpc_producer_stream", tenant, CommandInvalid("reports/weekly"))
	Report(logger, "grpc_producer_stream", tenant, BatchTooLarge(500, MaxBatchItems))
	Report(logger, "/v1/codeq/tasks", other, CommandInvalid("reports/daily"))

	after := counts(t)
	for kind, want := range map[string]float64{KindCommand: 5, KindBatch: 1, KindLease: 0, KindBody: 0, KindDelay: 0} {
		if got := after[kind] - before[kind]; got != want {
			t.Errorf("kind %s counted %v times, want %v", kind, got, want)
		}
	}

	got := lines(t, &buf)
	want := []map[string]any{
		{"kind": "command", "route": "/v1/codeq/tasks", "tenantId": tenant, "value": "reports/daily", "limit": commandRule},
		{"kind": "batch", "route": "grpc_producer_stream", "tenantId": tenant, "value": "500 items", "limit": "100 items"},
		{"kind": "command", "route": "/v1/codeq/tasks", "tenantId": other, "value": "reports/daily", "limit": commandRule},
	}
	if len(got) != len(want) {
		t.Fatalf("%d log lines, want %d:\n%v", len(got), len(want), got)
	}
	for i, line := range got {
		want[i]["level"], want[i]["event"] = "WARN", "codeq_upcoming_refusal"
		want[i]["msg"] = "v0.6.0 will refuse this request, see UPGRADING.md"
		delete(line, "time")
		if len(line) != len(want[i]) {
			t.Errorf("line %d has other fields: %v, want %v", i, line, want[i])
		}
		for key, value := range want[i] {
			if line[key] != value {
				t.Errorf("line %d: %s is %v, want %v", i, key, line[key], value)
			}
		}
	}
}

func TestReportWithoutALoggerUsesTheDefaultOne(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	Report(nil, "grpc_worker_stream", newTenant(), LeaseTooLong(86400))
	if got := lines(t, &buf); len(got) != 1 || got[0]["value"] != "86400 seconds" {
		t.Fatalf("default logger got %v, want one line", got)
	}
}

// The checks run on the hot paths, so a request within the limits must cost
// no allocation.
func TestARequestWithinTheLimitsAllocatesNothing(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	var runAt time.Time
	if allocs := testing.AllocsPerRun(1000, func() {
		Report(logger, "/v1/codeq/tasks", "tenant-a",
			BodyTooLarge(4096),
			BatchTooLarge(32, MaxBatchItems),
			CommandInvalid("GENERATE_MASTER"),
			DelayTooLong(60, runAt),
			LeaseTooLong(300))
	}); allocs != 0 {
		t.Fatalf("%v allocations for a request v0.6.0 accepts, want 0", allocs)
	}
}

// newLimiter returns a limiter on a clock the test moves.
func newLimiter() (*limiter, *time.Time) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &limiter{now: func() time.Time { return now }, last: map[limiterKey]time.Time{}}, &now
}

func TestLimiterLetsAKeyThroughOnceAMinute(t *testing.T) {
	t.Parallel()
	l, now := newLimiter()
	key := limiterKey{KindBody, "tenant-a"}
	for _, step := range []struct {
		wait time.Duration
		key  limiterKey
		want bool
	}{
		{0, key, true},
		{0, key, false},
		{0, limiterKey{KindBody, "tenant-b"}, true},
		{0, limiterKey{KindLease, "tenant-a"}, true},
		{time.Minute - time.Nanosecond, key, false},
		// A refused line does not extend the wait: the minute counts from the
		// line that was logged.
		{time.Nanosecond, key, true},
		{30 * time.Second, key, false},
		{30 * time.Second, key, true},
	} {
		*now = now.Add(step.wait)
		if got := l.allow(step.key); got != step.want {
			t.Fatalf("%v at %s: allowed=%v, want %v", step.key, now.Format(time.TimeOnly), got, step.want)
		}
	}
}

func TestLimiterForgetsTenantsAfterTheInterval(t *testing.T) {
	t.Parallel()
	l, now := newLimiter()
	for i := range 1000 {
		l.allow(limiterKey{KindDelay, "tenant-" + strconv.Itoa(i)})
	}
	*now = now.Add(30 * time.Second)
	l.allow(limiterKey{KindDelay, "recent"})
	*now = now.Add(30 * time.Second)
	l.allow(limiterKey{KindDelay, "new"})
	if len(l.last) != 2 {
		t.Fatalf("the limiter holds %d entries, want the 2 of the last minute", len(l.last))
	}
	if l.allow(limiterKey{KindDelay, "recent"}) {
		t.Fatal("a tenant logged 30 seconds ago was logged again")
	}
}

func TestLimiterLetsOneOfManyConcurrentCallersThrough(t *testing.T) {
	t.Parallel()
	l, _ := newLimiter()
	var wg sync.WaitGroup
	var allowed atomic.Int64
	for range 32 {
		wg.Go(func() {
			if l.allow(limiterKey{KindCommand, "tenant-a"}) {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 1 {
		t.Fatalf("%d callers were let through, want 1", allowed.Load())
	}
}
