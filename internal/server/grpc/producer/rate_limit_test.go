package producer

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestStreamCreatesDrawOnTheRateOfTheTenant: a create takes one token and so
// does each create of a batch. What is beyond the rate is refused by itself. The
// streams of one tenant share the tokens, and another tenant has its own.
func TestStreamCreatesDrawOnTheRateOfTheTenant(t *testing.T) {
	limiter := ratelimit.NewInMemoryLimiter()
	t.Cleanup(func() { _ = limiter.Close() })
	creator := &recordingCreator{}
	srv := New(oneByOne{creator}, nil, nil)
	srv.Limits = limits.Limits{MaxCreateBatch: 4}
	srv.RateLimits = ratelimit.NewAPI(limiter, ratelimit.Bucket{RequestsPerMinute: 1, BurstSize: 4}, ratelimit.Bucket{}, ratelimit.Bucket{})

	send := func(tenantID string, commands ...string) []string {
		sess := &streamSession{tenantID: tenantID}
		tasks := make([]*producerv1.CreateTask, len(commands))
		for i, command := range commands {
			tasks[i] = &producerv1.CreateTask{Seq: uint64(i), Command: command}
		}
		var acks []*producerv1.CreateAck
		if len(tasks) == 1 {
			acks = append(acks, srv.processCreate(context.Background(), sess, tasks[0]))
		} else {
			acks = srv.processBatch(context.Background(), sess, tasks)
		}
		codes := make([]string, len(acks))
		for i, ack := range acks {
			why := ack.GetRefusal()
			if codes[i] = why.GetCode(); ack.Ok != (why == nil) || ack.Seq != uint64(i) {
				t.Errorf("ack %d of %q: %+v", i, commands, ack)
			}
			if codes[i] != domain.ErrRateLimited.Code {
				continue
			}
			// The bucket fills with one token a minute.
			if wait := why.GetRetryAfter().AsDuration(); !strings.Contains(why.GetMessage(), "rateLimit.producer") || wait < time.Second || wait > time.Minute {
				t.Errorf("the refusal does not name its setting and the time until there is a token: %v", why)
			}
		}
		return codes
	}
	invalid, reserved, refused, limited := domain.ErrInvalidRequest.Code, domain.ErrEventTypeNotAllowed.Code, domain.ErrBatchRefused.Code, domain.ErrRateLimited.Code
	for _, step := range []struct {
		name     string
		tenantID string
		commands []string
		want     []string
	}{
		// A batch that is refused whole takes nothing.
		{"batch over a limit", "acme", []string{"a", "a", "a", "a", "a"}, []string{invalid, invalid, invalid, invalid, invalid}},
		{"batch with a reserved command", "acme", []string{"a", "cf-a"}, []string{refused, reserved}},
		{"create", "acme", []string{"first"}, []string{""}},
		{"batch that exceeds the rate", "acme", []string{"b", "b", "b", "over"}, []string{"", "", "", limited}},
		{"create after the burst", "acme", []string{"over"}, []string{limited}},
		{"another tenant", "globex", []string{"other"}, []string{""}},
	} {
		if got := send(step.tenantID, step.commands...); !slices.Equal(got, step.want) {
			t.Fatalf("%s: codes %q, want %q", step.name, got, step.want)
		}
	}
	if got, want := creator.created(), []string{"b", "b", "b", "first", "other"}; !slices.Equal(got, want) {
		t.Fatalf("created %q, want %q", got, want)
	}
}
