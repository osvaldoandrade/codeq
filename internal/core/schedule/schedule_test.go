package schedule

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type everyMinute struct{}

func (everyMinute) Next(t time.Time) time.Time { return t.Truncate(time.Minute).Add(time.Minute) }

func fakeParser(cron, _ string) (Expression, error) {
	if cron == badRule {
		return nil, &ValidationError{Field: fieldCron, Message: badRule}
	}
	return everyMinute{}, nil
}

const (
	badRule    = "bad"
	testTenant = "tenant-a"
)

var testNow = time.Date(2026, 10, 8, 10, 7, 30, 0, time.UTC)

func validSpec() Spec {
	return Spec{Cron: "* * * * *", Command: "SYNC", Payload: json.RawMessage(`{ "a" : 1 }`), Priority: 5}
}

func TestNewNormalizesAndComputesFirstSlot(t *testing.T) {
	t.Parallel()
	s, err := New(testTenant, "nightly-sync", validSpec(), fakeParser, testNow)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.ScheduleID != "tenant-a.nightly-sync" || string(s.Spec.Payload) != `{"a":1}` {
		t.Fatalf("identity/payload = %q %q", s.ScheduleID, s.Spec.Payload)
	}
	if !s.NextRunAt.Equal(time.Date(2026, 10, 8, 10, 8, 0, 0, time.UTC)) {
		t.Fatalf("NextRunAt = %s", s.NextRunAt)
	}
	longest := validSpec()
	longest.Command = " tenant.topic:v1@eu+" + strings.Repeat("a", 181) + " "
	if s, err := New(testTenant, "nightly-sync", longest, fakeParser, testNow); err != nil || len(s.Spec.Command) != 200 {
		t.Fatalf("command of 200 characters: %+v, %v; want it accepted without the spaces around it", s.Spec, err)
	}
	paused := validSpec()
	paused.Paused = true
	p, err := New(testTenant, "nightly-sync", paused, fakeParser, testNow)
	if err != nil || !p.NextRunAt.IsZero() {
		t.Fatalf("paused schedule NextRunAt = %s, %v; want zero", p.NextRunAt, err)
	}
}

func TestNewRejectsInvalidSpecs(t *testing.T) {
	t.Parallel()
	mutate := func(f func(*Spec)) Spec { s := validSpec(); f(&s); return s }
	for _, tc := range []struct {
		name, tenant, schedule string
		spec                   Spec
		field                  string
	}{
		{"bad tenant", "Tenant", "x", validSpec(), fieldTenant},
		{"bad name", testTenant, "Not_A_Label", validSpec(), fieldName},
		{"long name", testTenant, strings.Repeat("a", 201), validSpec(), fieldName},
		{"empty name", testTenant, "", validSpec(), fieldName},
		{"no cron", testTenant, "x", mutate(func(s *Spec) { s.Cron = " " }), fieldCron},
		{"embedded tz", testTenant, "x", mutate(func(s *Spec) { s.Cron = "CRON_TZ=UTC * * * * *" }), fieldCron},
		{"parser error", testTenant, "x", mutate(func(s *Spec) { s.Cron = badRule }), fieldCron},
		{"bad timezone", testTenant, "x", mutate(func(s *Spec) { s.Timezone = "Nowhere/City" }), fieldTimezone},
		{"no command", testTenant, "x", mutate(func(s *Spec) { s.Command = "" }), fieldCommand},
		{"command with a slash", testTenant, "x", mutate(func(s *Spec) { s.Command = "reports/daily" }), fieldCommand},
		{"command with a space", testTenant, "x", mutate(func(s *Spec) { s.Command = "reports daily" }), fieldCommand},
		{"command starts with a dash", testTenant, "x", mutate(func(s *Spec) { s.Command = "-reports" }), fieldCommand},
		{"command too long", testTenant, "x", mutate(func(s *Spec) { s.Command = strings.Repeat("a", 201) }), fieldCommand},
		{"priority", testTenant, "x", mutate(func(s *Spec) { s.Priority = 10 }), fieldPriority},
		{"attempts", testTenant, "x", mutate(func(s *Spec) { s.MaxAttempts = 101 }), fieldAttempts},
		{"webhook", testTenant, "x", mutate(func(s *Spec) { s.Webhook = "ftp://x" }), fieldWebhook},
		{"payload", testTenant, "x", mutate(func(s *Spec) { s.Payload = json.RawMessage(`{`) }), fieldPayload},
		{"negative jitter", testTenant, "x", mutate(func(s *Spec) { s.JitterSeconds = -1 }), fieldJitter},
		{"long jitter", testTenant, "x", mutate(func(s *Spec) { s.JitterSeconds = 3601 }), fieldJitter},
		{"overlap", testTenant, "x", mutate(func(s *Spec) { s.Overlap = "queue" }), fieldOverlap},
		{"no catch-up policy", testTenant, "x", mutate(func(s *Spec) { s.CatchUp = &CatchUp{Max: 5} }), fieldCatchUpPolicy},
		{"catch-up policy", testTenant, "x", mutate(func(s *Spec) { s.CatchUp = &CatchUp{Policy: "last"} }), fieldCatchUpPolicy},
		{"negative catch-up max", testTenant, "x", mutate(func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpAll, Max: -1} }), fieldCatchUpMax},
		{"large catch-up max", testTenant, "x", mutate(func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpAll, Max: 101} }), fieldCatchUpMax},
		{"catch-up max without all", testTenant, "x", mutate(func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpOne, Max: 1} }), fieldCatchUpMax},
	} {
		_, err := New(tc.tenant, tc.schedule, tc.spec, fakeParser, testNow)
		var v *ValidationError
		if !errors.As(err, &v) || v.Field != tc.field {
			t.Fatalf("%s: err %v, want a %s validation error", tc.name, err, tc.field)
		}
	}
}

func TestNewAcceptsTheFiringFields(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*Spec){
		"longest jitter":     func(s *Spec) { s.JitterSeconds = 3600 },
		"allow":              func(s *Spec) { s.Overlap = OverlapAllow },
		"skip":               func(s *Spec) { s.Overlap = OverlapSkip },
		"none":               func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpNone} },
		"one":                func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpOne} },
		"all":                func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpAll} },
		"all with a maximum": func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpAll, Max: 100} },
	} {
		spec := validSpec()
		change(&spec)
		s, err := New(testTenant, strings.Repeat("a", 200), spec, fakeParser, testNow)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// What the client wrote is stored as it is, defaults included.
		plain := spec
		plain.Payload = s.Spec.Payload
		if !SameSpec(s.Spec, plain) {
			t.Errorf("%s: stored as %+v", name, s.Spec)
		}
	}
}

func TestSameSpecAndTiming(t *testing.T) {
	t.Parallel()
	a, _ := New(testTenant, "x", validSpec(), fakeParser, testNow)
	b, _ := New(testTenant, "x", validSpec(), fakeParser, testNow.Add(time.Hour))
	if !SameSpec(a.Spec, b.Spec) {
		t.Fatal("identical specs (after payload normalization) must compare equal")
	}
	c := validSpec()
	c.Priority = 1
	cs, _ := New(testTenant, "x", c, fakeParser, testNow)
	if SameSpec(a.Spec, cs.Spec) || !SameTiming(a.Spec, cs.Spec) {
		t.Fatal("a priority change is a spec change with the same timing")
	}
	for name, change := range map[string]func(*Spec){
		"jitter":       func(s *Spec) { s.JitterSeconds = 5 },
		"overlap":      func(s *Spec) { s.Overlap = OverlapSkip },
		"catch-up":     func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpAll} },
		"catch-up max": func(s *Spec) { s.CatchUp = &CatchUp{Policy: CatchUpAll, Max: 5} },
	} {
		spec := validSpec()
		change(&spec)
		changed, _ := New(testTenant, "x", spec, fakeParser, testNow)
		again, _ := New(testTenant, "x", spec, fakeParser, testNow)
		if SameSpec(a.Spec, changed.Spec) || !SameTiming(a.Spec, changed.Spec) || !SameSpec(changed.Spec, again.Spec) {
			t.Errorf("%s: a change of it is a spec change with the same timing", name)
		}
	}
	// No payload and an empty one are the same spec.
	empty, none := validSpec(), validSpec()
	empty.Payload, none.Payload = json.RawMessage{}, nil
	es, _ := New(testTenant, "x", empty, fakeParser, testNow)
	ns, _ := New(testTenant, "x", none, fakeParser, testNow)
	if !SameSpec(es.Spec, ns.Spec) {
		t.Error("an empty payload differs from none")
	}
	d := validSpec()
	d.Timezone = "America/Sao_Paulo"
	ds, _ := New(testTenant, "x", d, fakeParser, testNow)
	if SameTiming(a.Spec, ds.Spec) {
		t.Fatal("a timezone change is a timing change")
	}
}

// Slot keys are distinct per schedule and slot, start with NUL so no client
// or binding idempotency key can equal them, and ignore the slot's zone.
func TestSlotKey(t *testing.T) {
	t.Parallel()
	slot := time.Date(2026, 10, 8, 10, 8, 0, 0, time.UTC)
	k := SlotKey("tenant-a.x", slot)
	if !strings.HasPrefix(k, "\x00") {
		t.Fatalf("slot key %q must start with NUL", k)
	}
	if SlotKey("tenant-a.x", slot.In(time.FixedZone("BRT", -3*3600))) != k {
		t.Fatal("the same instant in another zone must give the same key")
	}
	if SlotKey("tenant-a.x", slot.Add(time.Minute)) == k || SlotKey("tenant-b.x", slot) == k {
		t.Fatal("another slot or schedule must give another key")
	}
	if (Spec{}).TaskPayload() != "null" || validSpec().TaskPayload() == "null" {
		t.Fatal("TaskPayload: empty → null, set → the raw JSON")
	}
}

func TestSlotOf(t *testing.T) {
	t.Parallel()
	slot := time.Date(2026, 10, 8, 10, 8, 0, 0, time.UTC)
	if id, got, ok := SlotOf(SlotKey("tenant-a.x", slot.Add(time.Millisecond))); !ok || id != "tenant-a.x" || !got.Equal(slot) {
		t.Errorf("the key of a slot says %q, %s, %v", id, got, ok)
	}
	for _, key := range []string{
		"", "order-1", "tenant-a\x00order-1", "tenant-a\x00schedule\x00order-1",
		"\x00schedule\x00", "\x00schedule\x00tenant-a.x", "\x00schedule\x00tenant-a.x\x00", "\x00schedule\x00tenant-a.x\x00tomorrow",
		"\x00keyed\x00SYNC\x00schedule\x002026-10-08T10:08:00Z",
	} {
		if id, got, ok := SlotOf(key); ok {
			t.Errorf("the key %q is taken for the slot %s of %q", key, got, id)
		}
	}
}

func TestPast(t *testing.T) {
	t.Parallel()
	slot := time.Date(2026, 10, 8, 10, 8, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		next time.Time
		want bool
	}{
		"it waits for an earlier slot":                   {slot.Add(-time.Second), false},
		"it waits for the slot":                          {slot, false},
		"it waits for the slot, which has a millisecond": {slot.Add(time.Millisecond), false},
		"it waits for a later slot":                      {slot.Add(time.Second), true},
		"it waits for nothing":                           {time.Time{}, true},
	} {
		if got := (Schedule{NextRunAt: tc.next}).Past(slot); got != tc.want {
			t.Errorf("%s: past %v, want %v", name, got, tc.want)
		}
	}
}
