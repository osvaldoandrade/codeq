package callback

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	taskTrace   = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	sameTrace   = "00-0AF7651916CD43DD8448EB211C80319C-00f067aa0ba902b7-01"
	strangeOne  = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	brokenTrace = "0af7651916cd43dd"
)

// owed is the delivery of the end of a task, due at once.
func owed() Delivery {
	ending := held()
	ending.TraceParent, ending.TraceState = taskTrace, "vendor=1"
	id := EventID(&ending)
	ending.Status = domain.StatusCompleted
	return NewDelivery(NewEvent(id, &ending, "", nil, ended.Add(-time.Second)), &ending, ended)
}

func TestNewDelivery(t *testing.T) {
	t.Parallel()
	d := owed()
	want := Delivery{
		ID: d.ID, Type: TaskCompleted, TenantID: "acme", TaskID: "t-1", TaskCreatedAt: created, Command: "invoice.send",
		Webhook: held().Webhook, TraceParent: taskTrace, TraceState: "vendor=1",
		OccurredAt: ended.Add(-time.Second), DueAt: ended, RoundStartedAt: ended,
	}
	if d != want || d.ID == "" {
		t.Fatalf("the delivery is %+v, want %+v", d, want)
	}
	stored, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var read Delivery
	if err := json.Unmarshal(stored, &read); err != nil || read != d {
		t.Fatalf("%s is read as %+v, %v", stored, read, err)
	}
}

func TestSentIn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ own, submitted, want string }{
		"the trace of the task":          {taskTrace, sameTrace, sameTrace},
		"another trace":                  {taskTrace, strangeOne, taskTrace},
		"no trace":                       {taskTrace, "", taskTrace},
		"not a trace":                    {taskTrace, brokenTrace, taskTrace},
		"a task that has no trace":       {"", strangeOne, strangeOne},
		"a task that has a broken trace": {brokenTrace, strangeOne, strangeOne},
	} {
		d := Delivery{TraceParent: tc.own, TraceState: "own"}
		d.SentIn(tc.submitted, "submitted")
		wantState := "own"
		if tc.want == tc.submitted {
			wantState = "submitted"
		}
		if d.TraceParent != tc.want || d.TraceState != wantState {
			t.Errorf("%s: the callback continues %q %q, want %q %q", name, d.TraceParent, d.TraceState, tc.want, wantState)
		}
	}
}

// TestPolicyEndsARound: a round has its attempts and its window, whichever is over
// first.
func TestPolicyEndsARound(t *testing.T) {
	t.Parallel()
	refused := &Failure{Reason: "answered 503", Answered: true}
	policy := Policy{MaxAttempts: 3, Window: time.Hour}

	d, now := owed(), ended
	for attempt := 1; attempt <= 3; attempt++ {
		now = now.Add(time.Minute)
		next, again := policy.After(d, refused, now, 10*time.Second)
		if next.Attempts != attempt || next.RoundAttempts != attempt || !next.LastAttemptAt.Equal(now) || next.LastError != "answered 503" {
			t.Fatalf("after attempt %d: %+v", attempt, next)
		}
		if again != (attempt < 3) || again && !next.DueAt.Equal(now.Add(10*time.Second)) {
			t.Fatalf("after attempt %d: again %v at %s", attempt, again, next.DueAt)
		}
		if next.ID != d.ID || next.Webhook != d.Webhook || !next.RoundStartedAt.Equal(ended) || !next.OccurredAt.Equal(d.OccurredAt) {
			t.Fatalf("attempt %d changed the delivery: %+v", attempt, next)
		}
		d = next
	}

	if _, again := policy.After(owed(), refused, ended.Add(time.Hour), 0); !again {
		t.Error("an attempt at the very end of the window is not made")
	}
	if _, again := policy.After(owed(), refused, ended.Add(time.Hour), 1); again {
		t.Error("an attempt after the window is made")
	}
	if _, again := policy.After(owed(), &Failure{Reason: "not allowed", Final: true}, ended, 0); again {
		t.Error("an attempt that would fail the same way is made")
	}
}

// TestARoundWithoutALimit: nothing but the window ends it.
func TestARoundWithoutALimit(t *testing.T) {
	t.Parallel()
	policy := Policy{Window: time.Hour}
	d, again := owed(), true
	for now := ended; again; now = d.DueAt {
		d, again = policy.After(d, &Failure{Reason: "answered 503", Answered: true}, now, time.Second)
	}
	if d.RoundAttempts != 3601 || !d.LastAttemptAt.Equal(ended.Add(time.Hour)) {
		t.Fatalf("%d attempts until %s, want one in every second of the hour", d.RoundAttempts, d.LastAttemptAt)
	}
}

func TestARedeliveryStartsANewRound(t *testing.T) {
	t.Parallel()
	policy := Policy{MaxAttempts: 1, Window: time.Hour}
	given, again := policy.After(owed(), &Failure{Reason: "no answer"}, ended, time.Second)
	if again {
		t.Fatal("the delivery is not given up")
	}
	later := ended.Add(48 * time.Hour)
	if !policy.Late(given, later) {
		t.Fatal("the window lasts two days")
	}
	back := given.Again(later.In(time.FixedZone("BRT", -3*3600)))
	if policy.Late(back, later) || back.RoundAttempts != 0 || back.Attempts != 1 || back.LastError != "no answer" || back.DueAt != later || back.RoundStartedAt != later {
		t.Fatalf("the new round is %+v", back)
	}
	if next, _ := policy.After(back, &Failure{}, later, 0); next.Attempts != 2 || next.RoundAttempts != 1 {
		t.Fatalf("the attempts count on as %+v", next)
	}
}

func TestDestination(t *testing.T) {
	t.Parallel()
	for webhook, want := range map[string]string{
		"https://Receiver.Example/a?token=1":        "receiver.example:443",
		"https://user:pw@receiver.example.:443/b":   "receiver.example:443",
		"HTTPS://receiver.example":                  "receiver.example:443",
		"http://receiver.example/a":                 "receiver.example:80",
		"http://receiver.example:8080/a":            "receiver.example:8080",
		"http://[2001:DB8::1]:9000/a":               "[2001:db8::1]:9000",
		"http://10.0.0.1/a":                         "10.0.0.1:80",
		"":                                          "",
		"/only/a/path":                              "",
		"http://%zz/":                               "",
		"mailto:somebody@receiver.example?token=1x": "",
	} {
		if got := Destination(webhook); got != want {
			t.Errorf("%q goes to %q, want %q", webhook, got, want)
		}
		if got := Destination(" " + webhook + "\n"); got != want {
			t.Errorf("%q with space around it goes to %q, want %q", webhook, got, want)
		}
	}
}

func TestParseState(t *testing.T) {
	t.Parallel()
	for _, state := range []State{StatePending, StateFailed} {
		if got, err := ParseState(string(state)); err != nil || got != state {
			t.Errorf("%q is read as %q, %v", state, got, err)
		}
	}
	for _, text := range []string{"", "Failed", "delivered", " failed"} {
		if got, err := ParseState(text); !errors.Is(err, domain.ErrInvalidRequest) || got != "" {
			t.Errorf("%q is read as %q, %v", text, got, err)
		}
	}
}

// TestSign holds the signature to one that was computed with another program:
// printf '1766656800.{"id":"evt-1"}' | openssl dgst -sha256 -hmac 's3cret'.
func TestSign(t *testing.T) {
	t.Parallel()
	at := time.Unix(1766656800, 999).In(time.FixedZone("BRT", -3*3600))
	timestamp, signature := Sign("s3cret", at, []byte(`{"id":"evt-1"}`))
	if timestamp != "1766656800" || signature != "8408a587c9291422d5dec0379db88a48d7ba57a28abb7962c9dfd73de7e0baad" {
		t.Fatalf("signed as %s %s", timestamp, signature)
	}
	if _, other := Sign("another", at, []byte(`{"id":"evt-1"}`)); other == signature {
		t.Fatal("the secret makes no difference")
	}
}

func TestFailureIsAnError(t *testing.T) {
	t.Parallel()
	var failure *Failure
	if err := error(&Failure{Reason: "answered 500"}); !errors.As(err, &failure) || err.Error() != "answered 500" {
		t.Fatalf("%v", err)
	}
}
