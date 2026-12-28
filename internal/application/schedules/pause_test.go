package schedules

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

// TestAStoredScheduleCanAlwaysBePaused: what the server allows changes, and a schedule
// that it would not store today goes on. Whoever wants to stop it can pause it, and
// cannot do anything else with it.
func TestAStoredScheduleCanAlwaysBePaused(t *testing.T) {
	stored := schedule.Spec{Cron: "@every 30s", Command: "SYNC", Priority: 5, Webhook: "https://hooks.example.com/old", Payload: json.RawMessage(`{"full":true}`)}
	paused, changed := stored, stored
	paused.Paused = true
	changed.Paused, changed.Payload = true, nil

	for name, since := range map[string]Option{
		"its topic has other priorities": WithQueuePolicy(topicOfSync{allowed: []int{0, 1}}),
		"its topic wants an expiry":      WithQueuePolicy(topicOfSync{allowed: []int{5}, expires: true}),
		"it fires too often":             WithLimits(limits.Limits{MinScheduleIntervalSeconds: 60}),
		"its webhook is not allowed":     WithWebhookPolicy(&refusing{allowed: "https://hooks.example.com/new"}),
	} {
		t.Run(name, func(t *testing.T) {
			db, store, _, _ := openStorage(t, t.TempDir(), time.Now)
			t.Cleanup(func() { _ = db.Close() })
			before, now := NewService(store, ParseCron, time.Now), NewService(store, ParseCron, time.Now, since)
			put := func(svc *Service, name string, spec schedule.Spec) error {
				_, _, err := svc.Upsert(t.Context(), "acme", name, spec)
				return err
			}
			if err := put(before, "nightly", stored); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				what, name string
				spec       schedule.Spec
				refused    bool
			}{
				{"the same schedule again", "nightly", stored, true},
				{"a pause with another change", "nightly", changed, true},
				{"a new schedule that is paused", "another", paused, true},
				{"the pause", "nightly", paused, false},
				{"the pause once more", "nightly", paused, false},
				{"the resume", "nightly", stored, true},
			} {
				if err := put(now, tc.name, tc.spec); (err != nil) != tc.refused {
					t.Errorf("%s: %v, want refused=%v", tc.what, err, tc.refused)
				}
			}
			if got, err := store.Get(t.Context(), "acme", "nightly"); err != nil || !schedule.SameSpec(got.Spec, paused) || got.Version != 2 || !got.NextRunAt.IsZero() {
				t.Errorf("stored is %+v, %v; want the schedule, paused", got, err)
			}
		})
	}
}

// TestAPauseNeedsToKnowWhatIsStored: a node that cannot read it, as one that has just
// lost its lead, says so.
func TestAPauseNeedsToKnowWhatIsStored(t *testing.T) {
	fault := errors.New("not the leader any more")
	svc := NewService(&catalog{currentErr: fault}, ParseCron, time.Now)
	if _, _, err := svc.Upsert(t.Context(), "acme", "nightly", schedule.Spec{Cron: "@hourly", Command: "SYNC", Paused: true}); !errors.Is(err, fault) {
		t.Errorf("%v, want the error of the store", err)
	}
}
