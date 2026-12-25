package ratelimit

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	tenantA = "acme"
	tenantB = "globex"
)

// apiAt returns an API over a limiter whose clock the test moves.
func apiAt(t *testing.T, producer, worker, admin Bucket) (*API, *time.Time) {
	t.Helper()
	limiter := NewInMemoryLimiter()
	t.Cleanup(func() { _ = limiter.Close() })
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter.now = func() time.Time { return now }
	return NewAPI(limiter, producer, worker, admin), &now
}

// hits is what codeq_rate_limit_hits_total says about an operation.
func hits(t *testing.T, op Operation) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "codeq_rate_limit_hits_total" {
			continue
		}
		for _, series := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range series.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["scope"] == op.Scope && labels["operation"] == op.Name {
				return series.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// TestATenantHasOneBucketPerScope: a tenant that has used up one bucket keeps
// the others, and takes nothing from another tenant.
func TestATenantHasOneBucketPerScope(t *testing.T) {
	ctx := context.Background()
	api, now := apiAt(t, Bucket{RequestsPerMinute: 6, BurstSize: 2}, Bucket{RequestsPerMinute: 60, BurstSize: 1}, Bucket{RequestsPerMinute: 60, BurstSize: 1})
	refused := hits(t, CreateTask)
	for i := range 2 {
		if refusal := api.Take(ctx, CreateTask, tenantA); refusal != nil {
			t.Fatalf("request %d of a burst of 2: %v", i+1, refusal.Err())
		}
	}
	refusal := api.Take(ctx, CreateTask, tenantA)
	if refusal == nil || refusal.Operation != CreateTask || refusal.RetryAfterSeconds != 10 {
		t.Fatalf("a request over the burst: %+v, want a refusal for the 10 seconds a token takes", refusal)
	}
	if got := hits(t, CreateTask) - refused; got != 1 {
		t.Fatalf("the metric counts %v refusals, want 1", got)
	}
	for name, other := range map[string]*Refusal{
		"another scope":  api.Take(ctx, Claim, tenantA),
		"another tenant": api.Take(ctx, CreateTask, tenantB),
	} {
		if other != nil {
			t.Fatalf("%s: %v", name, other.Err())
		}
	}
	*now = now.Add(10 * time.Second)
	if again := api.Take(ctx, CreateTask, tenantA); again != nil {
		t.Fatalf("a request after the wait: %v", again.Err())
	}
}

// TestARefusalSaysWhatToDo: the text names the setting and the wait, because an
// ack of a stream has nothing else that does.
func TestARefusalSaysWhatToDo(t *testing.T) {
	err := (&Refusal{Operation: Claim, RetryAfterSeconds: 7}).Err()
	if !errors.Is(err, domain.ErrRateLimited) || !strings.Contains(err.Message, "rateLimit.worker") || !strings.Contains(err.Message, "7 seconds") {
		t.Fatalf("got %v", err)
	}
}

// answers is a limiter that always gives the same answer.
type answers struct {
	decision Decision
	err      error
}

func (a answers) Allow(context.Context, string, string, Bucket) (Decision, error) {
	return a.decision, a.err
}

func TestWhatLimitsNothing(t *testing.T) {
	ctx := context.Background()
	full := Bucket{RequestsPerMinute: 1, BurstSize: 1}
	for name, api := range map[string]*API{
		"no API":                nil,
		"no bucket":             NewAPI(answers{}, Bucket{}, Bucket{}, Bucket{}),
		"a rate without burst":  NewAPI(answers{}, Bucket{RequestsPerMinute: 1}, Bucket{}, Bucket{}),
		"a burst without rate":  NewAPI(answers{}, Bucket{BurstSize: 1}, Bucket{}, Bucket{}),
		"a limiter that failed": NewAPI(answers{err: errors.New("down")}, full, full, full),
	} {
		if refusal := api.Take(ctx, CreateTask, tenantA); refusal != nil {
			t.Errorf("%s: %v", name, refusal.Err())
		}
		if err := api.Wait(ctx, CreateTask, tenantA); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A wait that is not a whole second is rounded up, and never zero.
	for wait, want := range map[time.Duration]int{0: 1, 10 * time.Millisecond: 1, 1001 * time.Millisecond: 2} {
		api := NewAPI(answers{decision: Decision{RetryAfter: wait}}, full, full, full)
		if refusal := api.Take(ctx, Cleanup, tenantA); refusal == nil || refusal.RetryAfterSeconds != want {
			t.Errorf("a wait of %s: %+v, want %d", wait, refusal, want)
		}
	}
}
