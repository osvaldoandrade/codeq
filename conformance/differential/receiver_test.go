package differential

import (
	"fmt"
	"testing"
	"time"
)

// tells is a callback for the task with an ID, sent at the second of a step.
func tells(id string, step, attempt int) callback {
	at := time.Date(2026, time.December, 25, 10, 0, 20+step, int(500*time.Microsecond), time.UTC)
	event := fmt.Sprintf("evt-%016x-%s", step, id)
	return callback{event, fmt.Sprintf("%s attempt %d at %s", id, attempt, at.Format(time.RFC3339Nano)), at}
}

func TestCallbacksAreComparedInTheOrderOfTheirEvents(t *testing.T) {
	t.Parallel()
	want := []callback{tells(idA, 1, 1), tells(idA, 1, 2), tells(idA, 2, 1)}
	for name, test := range map[string]struct {
		got  []callback
		same bool
	}{
		"as they were":                  {[]callback{tells(idB, 1, 1), tells(idB, 1, 2), tells(idB, 2, 1)}, true},
		"the later event first":         {[]callback{tells(idB, 2, 1), tells(idB, 1, 1), tells(idB, 1, 2)}, true},
		"the attempts in another order": {[]callback{tells(idB, 1, 2), tells(idB, 1, 1), tells(idB, 2, 1)}, false},
		"one of them is missing":        {[]callback{tells(idB, 1, 1), tells(idB, 1, 2)}, false},
		"none has come":                 {nil, false},
		"the first event once more":     {[]callback{tells(idB, 1, 1), tells(idB, 1, 2), tells(idB, 1, 1)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := matching(t, 0)
			if why := m.text(idA, idB); why != "" {
				t.Fatal(why)
			}
			found := m.callbacks([2][]callback{append([]callback{}, want...), test.got})
			if (len(found) == 0) != test.same {
				t.Errorf("found %q", found)
			}
		})
	}
}
