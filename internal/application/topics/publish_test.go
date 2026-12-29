package topics

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// messageStore answers every publish with out and err, and keeps the last message.
type messageStore struct {
	out   fanout.Published
	err   error
	calls int
	last  fanout.Message
}

func (s *messageStore) Publish(_ context.Context, m fanout.Message) (fanout.Published, error) {
	s.calls++
	s.last = m
	out := s.out
	out.MessageID = m.ID
	return out, s.err
}

// onlyHost allows the webhooks of one host.
type onlyHost string

func (h onlyHost) Check(rawURL string) error {
	if strings.Contains(rawURL, string(h)) {
		return nil
	}
	return domain.ErrInvalidRequest.Withf("destination not allowed")
}

type publisherFixture struct {
	*Publisher
	store *messageStore
	// closed is what the cluster waits for before messages can be published.
	closed error
}

var publishedAt = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func newPublisherFixture() *publisherFixture {
	f := &publisherFixture{store: &messageStore{}}
	f.Publisher = NewPublisher(f.store, onlyHost("example.com"), limits.Limits{MaxDelaySeconds: 60},
		func() error { return f.closed }, func() time.Time { return publishedAt })
	return f
}

func TestPublishGivesTheStoreAWholeMessage(t *testing.T) {
	f := newPublisherFixture()
	m := fanout.Message{
		TenantID: "payments", Topic: "orders", Payload: `{"n":1}`, Priority: 3, Webhook: "https://example.com/done",
		Metadata: map[string]string{"region": "eu"}, MaxAttempts: 7, MaxDeferrals: 2, ConcurrencyKey: "account-1", ConcurrencyLimit: 2,
	}
	out, err := f.Publish(t.Context(), m, time.Time{}, 30)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := uuid.Parse(out.MessageID); err != nil || id.Version() != 7 {
		t.Fatalf("a message without an ID gets %q", out.MessageID)
	}
	want := m
	want.ID, want.VisibleAt = out.MessageID, publishedAt.Add(30*time.Second)
	want.TraceParent, want.TraceState = f.store.last.TraceParent, f.store.last.TraceState
	if !reflect.DeepEqual(f.store.last, want) {
		t.Errorf("stored %+v\nwant   %+v", f.store.last, want)
	}

	m.ID, m.MaxAttempts = "order-1", -1
	runAt := publishedAt.Add(time.Minute)
	if out, err = f.Publish(t.Context(), m, runAt, 5); err != nil || out.MessageID != "order-1" {
		t.Fatalf("a message with an ID: %+v, %v", out, err)
	}
	if got := f.store.last; !got.Named || got.ID != "order-1" || got.MaxAttempts != 0 || !got.VisibleAt.Equal(runAt) {
		t.Errorf("stored %+v", got)
	}
}

// The tasks of a message belong to the trace of the request that published it.
func TestPublishKeepsTheTrace(t *testing.T) {
	stop, err := tracing.Setup(context.Background(), tracing.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stop(context.Background()) })
	const parent, state = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "vendor=1"
	f := newPublisherFixture()
	if _, err := f.Publish(tracing.ContextWithRemoteParent(t.Context(), parent, state), fanout.Message{Topic: "orders"}, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	if got := f.store.last; got.TraceParent != parent || got.TraceState != state {
		t.Errorf("the message has the trace %q, %q", got.TraceParent, got.TraceState)
	}
}

func TestPublishRefusesBeforeItStores(t *testing.T) {
	for name, tc := range map[string]struct {
		m     fanout.Message
		runAt time.Time
		delay int
		want  string
	}{
		"an ID that is too long":        {m: fanout.Message{ID: strings.Repeat("a", 137)}, want: "'messageId'"},
		"an ID with a slash":            {m: fanout.Message{ID: "a/b"}, want: "'messageId'"},
		"a webhook that is no URL":      {m: fanout.Message{Webhook: "done"}, want: "'webhook'"},
		"a webhook that is not allowed": {m: fanout.Message{Webhook: "https://10.0.0.1"}, want: "destination not allowed"},
		"a negative maxDeferrals":       {m: fanout.Message{MaxDeferrals: -1}, want: "'maxDeferrals'"},
		"metadata over its limits":      {m: fanout.Message{Metadata: map[string]string{"": "x"}}, want: "metadata"},
		"a key with a slash":            {m: fanout.Message{ConcurrencyKey: "a/b"}, want: "'concurrencyKey'"},
		"a limit without a key":         {m: fanout.Message{ConcurrencyLimit: 1}, want: "'concurrencyLimit'"},
		"a delay over the limit":        {delay: 61, want: "'delaySeconds'"},
		"a time over the limit":         {runAt: publishedAt.Add(time.Hour), want: "'runAt'"},
	} {
		f := newPublisherFixture()
		out, err := f.Publish(t.Context(), tc.m, tc.runAt, tc.delay)
		if !errors.Is(err, domain.ErrInvalidRequest) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
		if f.store.calls != 0 || !reflect.DeepEqual(out, fanout.Published{}) {
			t.Errorf("%s: %d calls of the store, %+v", name, f.store.calls, out)
		}
	}

	f := newPublisherFixture()
	f.closed = domain.ErrFeatureUnavailable
	if _, err := f.Publish(t.Context(), fanout.Message{Topic: "orders"}, time.Time{}, 0); !errors.Is(err, f.closed) || f.store.calls != 0 {
		t.Errorf("while the cluster is upgraded: %v, %d calls", err, f.store.calls)
	}
	if err := f.Available(); !errors.Is(err, f.closed) {
		t.Errorf("Available: %v", err)
	}
}

// counted reads one of the counters that have the label topic.
func counted(t *testing.T, name, topic string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, series := range family.GetMetric() {
			if label := series.GetLabel(); len(label) == 1 && label[0].GetName() == "topic" && label[0].GetValue() == topic {
				return series.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// Whatever a publish has stored is counted, also when the publish failed later. The
// publisher learns the ID to repeat it with.
func TestPublishCountsWhatItStored(t *testing.T) {
	broken := errors.New("disk fault")
	for name, tc := range map[string]struct {
		out            fanout.Published
		err            error
		messages, copy float64
	}{
		"a new message":            {out: fanout.Published{Stored: 2}, messages: 1, copy: 2},
		"nobody subscribes":        {out: fanout.Published{}, messages: 1},
		"a repeat":                 {out: fanout.Published{Repeated: true}},
		"a repeat that completes":  {out: fanout.Published{Repeated: true, Stored: 1}, messages: 1, copy: 1},
		"a failure":                {err: broken},
		"a failure in the middle":  {out: fanout.Published{Stored: 1}, err: broken, copy: 1},
		"a repeat fails like this": {out: fanout.Published{Repeated: true}, err: broken},
	} {
		f := newPublisherFixture()
		f.store.out, f.store.err = tc.out, tc.err
		// The counters are those of the process, in which the test can run twice.
		messages, copied := counted(t, "codeq_topic_published_total", name), counted(t, "codeq_topic_fanout_tasks_total", name)
		out, err := f.Publish(t.Context(), fanout.Message{ID: "m-1", TenantID: "payments", Topic: name}, time.Time{}, 0)
		if !errors.Is(err, tc.err) || out.MessageID != "m-1" {
			t.Errorf("%s: %+v, %v", name, out, err)
		}
		if got := counted(t, "codeq_topic_published_total", name) - messages; got != tc.messages {
			t.Errorf("%s: %v messages were counted, want %v", name, got, tc.messages)
		}
		if got := counted(t, "codeq_topic_fanout_tasks_total", name) - copied; got != tc.copy {
			t.Errorf("%s: %v tasks were counted, want %v", name, got, tc.copy)
		}
	}
}
