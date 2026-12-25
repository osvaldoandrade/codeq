package fanout

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	tenant  = "acme"
	topic   = "orders"
	billing = "billing"
	search  = "search"
	audit   = "audit"
)

var now = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func subscription(t *testing.T, name string, attempts int, filter map[string]string) queuetopic.Subscription {
	t.Helper()
	sub, err := queuetopic.NewSubscription(tenant, topic, name, queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: attempts}, &queuetopic.Filter{Metadata: filter}, now)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func TestValidID(t *testing.T) {
	longest := strings.Repeat("m", 136)
	for id, want := range map[string]bool{
		"m-42": true, "order:42@eu": true, longest: true,
		"": false, longest + "m": false, "-m": false, "a/b": false, "a b": false,
	} {
		if got := ValidID(id); got != want {
			t.Errorf("ValidID(%q) = %v, want %v", id, got, want)
		}
	}
	// The longest ID and the longest name still make a task ID.
	if id := CopyID(longest, strings.Repeat("s", 63)); !domain.ValidTaskID(id) {
		t.Errorf("a copy would have the ID %q, which no task can have", id)
	}
	if !errors.Is(ErrInvalidID, domain.ErrInvalidRequest) || !strings.Contains(ErrInvalidID.Message, "1-136 characters") {
		t.Errorf("the refusal is %v", ErrInvalidID)
	}
}

func TestAccepting(t *testing.T) {
	subs := []queuetopic.Subscription{
		subscription(t, audit, 1, nil),
		subscription(t, billing, 1, map[string]string{"region": "eu", "kind": "paid"}),
		subscription(t, search, 1, map[string]string{"region": "eu"}),
	}
	for name, tc := range map[string]struct {
		metadata map[string]string
		want     []string
	}{
		"no metadata":     {nil, []string{audit}},
		"another value":   {map[string]string{"region": "us", "kind": "paid"}, []string{audit}},
		"one of the two":  {map[string]string{"region": "eu"}, []string{audit, search}},
		"more than asked": {map[string]string{"region": "eu", "kind": "paid", "owner": "x"}, []string{audit, billing, search}},
	} {
		if got := (Message{Metadata: tc.metadata}).Accepting(subs); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if got := (Message{}).Accepting(nil); got != nil {
		t.Errorf("a topic without subscriptions: %v", got)
	}
}

func TestCopy(t *testing.T) {
	sub := subscription(t, billing, 7, nil)
	recipients := Recipients{{audit, billing}, {search}}
	m := Message{
		ID: "m-42", TenantID: tenant, Topic: topic, Payload: `{"n":1}`, Priority: 12, Webhook: "https://example.com/done",
		Metadata: map[string]string{"region": "eu"}, MaxDeferrals: 3, TraceParent: "00-a-b-01", TraceState: "k=v",
		ConcurrencyKey: "account-1", ConcurrencyLimit: 2,
	}
	want := &domain.Task{
		ID: "m-42:billing", Command: "orders:billing", Payload: `{"n":1}`, Priority: 9, Webhook: "https://example.com/done",
		Metadata: map[string]string{"region": "eu"}, MaxAttempts: 7, MaxDeferrals: 3, TraceParent: "00-a-b-01", TraceState: "k=v",
		ConcurrencyKey: "account-1", ConcurrencyLimit: 2, Status: domain.StatusPending, LastKnownLocation: domain.LocationPending, TenantID: tenant, CreatedAt: now, UpdatedAt: now,
		MessageID: "m-42", Subscription: billing, Recipients: recipients,
	}
	if got := m.Copy(sub, recipients, now); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}

	m.MaxAttempts, m.VisibleAt = 2, now.Add(time.Second)
	if got := m.Copy(sub, recipients, now); got.MaxAttempts != 2 || got.LastKnownLocation != domain.LocationDelayed || !m.Delayed(now) {
		t.Errorf("a message with attempts of its own for later: %+v", got)
	}
	if m.Delayed(m.VisibleAt) {
		t.Error("a message whose time has come is still delayed")
	}
}

// In an ordered queue a copy with a higher priority would pass the messages before
// it. So all copies have the one priority of the queue there.
func TestCopyForAnOrderedSubscription(t *testing.T) {
	policy := queuetopic.Policy{PriorityTiers: []int{4}, MaxAttempts: 1, Dispatch: queuetopic.Dispatch{Ordered: true}}
	sub, err := queuetopic.NewSubscription(tenant, topic, audit, policy, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, priority := range []int{0, 4, 9} {
		if got := (Message{ID: "m-42", Priority: priority}).Copy(sub, nil, now); got.Priority != 4 {
			t.Errorf("a message with the priority %d has %d for an ordered subscription, want 4", priority, got.Priority)
		}
	}
}

func TestWritten(t *testing.T) {
	recipients := Recipients{{audit, billing}, {search}, {"last"}}
	for name, tc := range map[string]struct {
		there []string
		want  int
	}{
		"no copy is left":                 {nil, 0},
		"one copy of the first group":     {[]string{billing}, 1},
		"the second group":                {[]string{audit, billing, search}, 2},
		"only a later group is left":      {[]string{search}, 2},
		"the last group":                  {[]string{"last"}, 3},
		"a copy for somebody else":        {[]string{"other"}, 0},
		"all but the group in the middle": {[]string{audit, "last"}, 3},
	} {
		if got := recipients.Written(func(name string) bool { return slices.Contains(tc.there, name) }); got != tc.want {
			t.Errorf("%s: %d groups were written, want %d", name, got, tc.want)
		}
	}
}

func TestIsCopy(t *testing.T) {
	sub := subscription(t, billing, 1, nil)
	m := Message{ID: "m-42", TenantID: tenant, Topic: topic, Payload: `{"a":1234567890123456789,"b":[true,null]}`, Metadata: map[string]string{"region": "eu"}}
	for name, tc := range map[string]struct {
		change   func(*domain.Task)
		copied   bool
		conflict bool
	}{
		"the copy":                        {change: func(*domain.Task) {}, copied: true},
		"after deliveries":                {change: func(c *domain.Task) { c.Status, c.Attempts, c.Priority = domain.StatusFailed, 3, 4 }, copied: true},
		"the same value, written another": {change: func(c *domain.Task) { c.Payload = "{ \"b\": [true, null], \"a\": 1234567890123456789 }" }, copied: true},
		"another payload":                 {change: func(c *domain.Task) { c.Payload = `{"a":1234567890123456789,"b":[true]}` }, conflict: true},
		"the same number as a float64":    {change: func(c *domain.Task) { c.Payload = `{"a":1234567890123456788,"b":[true,null]}` }, conflict: true},
		"no JSON":                         {change: func(c *domain.Task) { c.Payload = `{"a":1234567890123456789` }, conflict: true},
		"more than one value":             {change: func(c *domain.Task) { c.Payload = m.Payload + `1` }, conflict: true},
		"other metadata":                  {change: func(c *domain.Task) { c.Metadata = map[string]string{"region": "us"} }, conflict: true},
		"no metadata":                     {change: func(c *domain.Task) { c.Metadata = nil }, conflict: true},
		"a task of another tenant":        {change: func(c *domain.Task) { c.TenantID = "umbrella" }},
		"a task somebody created":         {change: func(c *domain.Task) { c.MessageID, c.Subscription, c.Recipients = "", "", nil }},
		"a copy of another topic":         {change: func(c *domain.Task) { c.Command = "returns:billing" }},
		"a copy of another subscription":  {change: func(c *domain.Task) { c.Subscription = search }},
	} {
		stored := m.Copy(sub, Recipients{{billing}}, now)
		tc.change(stored)
		copied, err := m.IsCopy(stored, billing)
		if copied != tc.copied || errors.Is(err, domain.ErrTaskIDConflict) != tc.conflict || (err != nil) != tc.conflict {
			t.Errorf("%s: copied %v, error %v", name, copied, err)
		}
	}
}

func TestPublished(t *testing.T) {
	out := Published{MessageID: "m-42", Tasks: []Copy{}}
	out.Add(search)
	out.Add(billing, audit)
	want := []Copy{{audit, "m-42:audit"}, {billing, "m-42:billing"}, {search, "m-42:search"}}
	if !slices.Equal(out.Tasks, want) {
		t.Errorf("tasks %v, want %v", out.Tasks, want)
	}
}
