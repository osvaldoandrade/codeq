package remote

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var errRefusedConnection = errors.New("connection refused")

func TestJudge(t *testing.T) {
	named := domain.ErrRateLimited.Withf("slow down")
	named.RetryAfter = 7 * time.Second
	verdicts := map[string]struct {
		err  error
		want Verdict
		wait time.Duration
	}{
		"no node answers":         {err: &Failure{Err: errRefusedConnection}, want: Unsent},
		"the connection broke":    {err: &Failure{Sent: true, Err: errRefusedConnection}, want: Unclear},
		"no leader":               {err: domain.ErrLeaderUnavailable, want: Later, wait: time.Second},
		"a wait of the server":    {err: named, want: Later, wait: 7 * time.Second},
		"unknown":                 {err: domain.ErrOutcomeUnknown, want: Unclear},
		"the forward timed out":   {err: domain.ErrLeaderForwardTimeout, want: Unclear},
		"the forward broke":       {err: domain.ErrLeaderForwardInterrupted, want: Unclear},
		"the server failed":       {err: domain.ErrInternal.Withf("oops"), want: Unclear},
		"a part was applied":      {err: domain.ErrPublishIncomplete, want: Unclear},
		"refused":                 {err: domain.ErrInvalidRequest, want: Refused},
		"not offered":             {err: domain.ErrFeatureUnavailable, want: Refused},
		"an error of the client":  {err: errors.New("cannot be encoded"), want: Refused},
		"that of a token source":  {err: &SourceError{Err: errRefusedConnection}, want: Refused},
		"wrapped":                 {err: fmt.Errorf("claim: %w", domain.ErrLeaderUnavailable), want: Later, wait: time.Second},
		"a later code of failure": {err: &Failure{Sent: true, Err: &domain.Error{Code: "shard_moved"}}, want: Unclear},
	}
	for name, v := range verdicts {
		if got, wait := Judge(v.err); got != v.want || wait != v.wait {
			t.Errorf("%s: got %v after %v, want %v after %v", name, got, wait, v.want, v.wait)
		}
	}
}

func TestFailureSaysWhetherItMayHaveBeenApplied(t *testing.T) {
	sent := error(&Failure{Sent: true, Err: errRefusedConnection})
	if !errors.Is(sent, errRefusedConnection) || !errors.Is(sent, domain.ErrOutcomeUnknown) {
		t.Errorf("%v matches its reason and an unknown outcome", sent)
	}
	unsent := error(&Failure{Err: errRefusedConnection})
	if !errors.Is(unsent, errRefusedConnection) || errors.Is(unsent, domain.ErrOutcomeUnknown) {
		t.Errorf("%v matches its reason and no unknown outcome", unsent)
	}
}

func TestEnded(t *testing.T) {
	why := errors.New("the user has left")
	contexts := map[string]struct {
		end  func(context.Context) context.Context
		want []error
		not  error
	}{
		"cancelled": {
			end:  func(ctx context.Context) context.Context { ctx, c := context.WithCancel(ctx); c(); return ctx },
			want: []error{context.Canceled},
		},
		"with a cause": {
			end:  func(ctx context.Context) context.Context { ctx, c := context.WithCancelCause(ctx); c(why); return ctx },
			want: []error{context.Canceled, why},
		},
		"the client was closed": {
			end: func(ctx context.Context) context.Context {
				ctx, c := context.WithCancelCause(ctx)
				c(ErrClosed)
				return ctx
			},
			want: []error{ErrClosed}, not: context.Canceled,
		},
	}
	for name, c := range contexts {
		got := Ended(c.end(t.Context()))
		for _, want := range c.want {
			if !errors.Is(got, want) {
				t.Errorf("%s: %v does not match %v", name, got, want)
			}
		}
		if c.not != nil && errors.Is(got, c.not) {
			t.Errorf("%s: %v matches %v", name, got, c.not)
		}
	}
}

// script is a server that gives its answers one after another, and the last one for
// good.
type script struct {
	answers []error
	tries   int
}

func (s *script) try() (string, error) {
	err := s.answers[min(s.tries, len(s.answers)-1)]
	s.tries++
	if err != nil {
		return "", err
	}
	return "done", nil
}

func TestRepeatUntilAnswered(t *testing.T) {
	unsent, broken := &Failure{Err: errRefusedConnection}, &Failure{Sent: true, Err: errRefusedConnection}
	s := &script{answers: []error{unsent, broken, domain.ErrInternal, domain.ErrOutcomeUnknown, nil}}
	got, err := Repeat(t.Context(), NewAddresses([]string{"a", "b"}), s.try)
	if err != nil || got != "done" || s.tries != 5 {
		t.Fatalf("got %q, %v after %d tries", got, err, s.tries)
	}
}

func TestRepeatReturnsARefusalAtOnce(t *testing.T) {
	for _, refusal := range []error{
		domain.ErrInvalidRequest, domain.ErrQueueFull, domain.ErrRateLimited, domain.ErrStorageCapacity,
		&SourceError{Err: errRefusedConnection},
	} {
		s := &script{answers: []error{refusal}}
		if _, err := Repeat(t.Context(), NewAddresses([]string{"a"}), s.try); !errors.Is(err, refusal) || s.tries != 1 {
			t.Errorf("%v after %d tries, want %v after one", err, s.tries, refusal)
		} else if errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("%v says that the request may have been applied", err)
		}
	}
}

// A refusal does not say what became of the try before it: the limit of the rate, for
// example, is checked before the server looks whether it has the task.
func TestRepeatRemembersATryThatMayHaveBeenApplied(t *testing.T) {
	s := &script{answers: []error{&Failure{Sent: true, Err: errRefusedConnection}, domain.ErrRateLimited}}
	_, err := Repeat(t.Context(), NewAddresses([]string{"a", "b"}), s.try)
	if !errors.Is(err, domain.ErrRateLimited) || !errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Errorf("got %v, want a refusal that leaves the outcome open", err)
	}
	if _, again := domain.RetryAfter(err); again {
		t.Error("domain.RetryAfter says that nothing has happened")
	}
}

func TestRepeatEndsWithTheContext(t *testing.T) {
	unsent, broken := &Failure{Err: errRefusedConnection}, &Failure{Sent: true, Err: errRefusedConnection}
	outages := map[string]struct {
		answers []error
		unclear bool
		text    string
	}{
		"nothing was sent":            {answers: []error{unsent}, text: "connection refused"},
		"it may have been applied":    {answers: []error{broken, unsent}, unclear: true, text: "connection refused"},
		"no node leads":               {answers: []error{domain.ErrLeaderUnavailable}, text: "leader_unavailable"},
		"the server failed only once": {answers: []error{domain.ErrInternal, unsent}, unclear: true, text: "connection refused"},
	}
	for name, outage := range outages {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			s := &script{answers: outage.answers}
			_, err := Repeat(ctx, NewAddresses([]string{"a"}), s.try)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), outage.text) {
				t.Errorf("got %v, want the end of the context and %q", err, outage.text)
			}
			if got := errors.Is(err, domain.ErrOutcomeUnknown); got != outage.unclear {
				t.Errorf("%v: may have been applied is %v, want %v", err, got, outage.unclear)
			}
		})
	}
}

func TestRepeatEndsInTheMiddleOfATry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	tries := 0
	_, err := Repeat(ctx, NewAddresses([]string{"a", "b"}), func() (string, error) {
		if tries++; tries == 1 {
			return "", &Failure{Err: errRefusedConnection}
		}
		cancel()
		return "", &Failure{Sent: true, Err: Ended(ctx)}
	})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, domain.ErrOutcomeUnknown) || !errors.Is(err, errRefusedConnection) {
		t.Errorf("got %v, want the end, the open outcome and the failure before it", err)
	}
}

// With three nodes and one that leads, a client finds it without a pause.
func TestRepeatAsksEveryNodeBeforeItWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &script{answers: []error{domain.ErrLeaderUnavailable, domain.ErrLeaderUnavailable, nil}}
		began := time.Now()
		if _, err := Repeat(t.Context(), NewAddresses([]string{"a", "b", "c"}), s.try); err != nil {
			t.Fatal(err)
		}
		// The server names a second for leader_unavailable. The clock of the bubble goes
		// on only while the client waits, so a pause shows however fast the machine is.
		if took := time.Since(began); took != 0 {
			t.Errorf("it took %v to ask three nodes", took)
		}
	})
}
