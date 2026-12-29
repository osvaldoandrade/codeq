package membership

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/osvaldoandrade/codeq/internal/core/membership"
)

// gather runs a Gatherer until stop is called.
func gather(ctx context.Context, h Handover) (stop func()) {
	gatherer := NewGatherer(h, h.Groups.(interface {
		Leadership(group int) core.Leadership
	}).Leadership, core.GatherAfter)
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() { gatherer.Run(ctx) })
	return func() { cancel(); running.Wait() }
}

func TestOneNodeComesToLeadEveryGroup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2", "n3", "n1", "n2")
		nodes := map[string]*record{}
		for _, id := range []string{"n1", "n2", "n3"} {
			h, r := m.handover(id)
			defer gather(t.Context(), h)()
			nodes[id] = r
		}
		time.Sleep(core.GatherAfter - time.Millisecond)
		if got := m.leaders(); !slices.Equal(got, []string{"n1", "n2", "n3", "n1", "n2"}) {
			t.Fatalf("the leaders are %q before the wait is over", got)
		}
		time.Sleep(time.Second)
		if got := m.leaders(); !slices.Equal(got, []string{"n1", "n1", "n1", "n1", "n1"}) {
			t.Fatalf("the leaders are %q", got)
		}
		time.Sleep(time.Hour)
		for id, want := range map[string][]string{
			"n1": nil,
			"n2": {"1 leaders_apart moved after 3s", "4 leaders_apart moved after 3s"},
			"n3": {"2 leaders_apart moved after 3s"},
		} {
			if got := nodes[id].done(); !slices.Equal(got, want) {
				t.Errorf("%s has done %q, want %q", id, got, want)
			}
		}
		if log := nodes["n3"].said(); !strings.Contains(log, "event="+eventHandedOver) || !strings.Contains(log, "shard=2 to=n1 reason=leaders_apart") {
			t.Errorf("the log of n3 says %s", log)
		}
	})
}

// A node that cannot lead gets nothing, and the group does not stop for it. Once it
// can, it does not have to wait any longer than after an election.
func TestAGroupStaysWhileTheOtherNodeCannotTakeIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(m *model, unfit bool)
		ready  error
		asks   time.Duration // how long a handover takes to find out
	}{
		"it gets no log":      {change: func(m *model, unfit bool) { m.nodes["n1"].deaf = unfit }},
		"it is shutting down": {change: func(*model, bool) {}, ready: errShutsDown, asks: readyWithin},
		"it does not vote": {change: func(m *model, unfit bool) {
			m.groups[1].server("n1").Voter = !unfit
			m.replicate()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newModel(t, 3, "n1", "n2")
				unfit := true
				change := func(to bool) {
					m.mu.Lock()
					defer m.mu.Unlock()
					unfit = to
					tc.change(m, to)
				}
				change(true)
				h, r := m.handover("n2")
				h.Ready = func(context.Context, string) error {
					m.mu.Lock()
					defer m.mu.Unlock()
					if unfit {
						return tc.ready
					}
					return nil
				}
				defer gather(t.Context(), h)()
				want := make([]string, 3)
				time.Sleep(3*(core.GatherAfter+tc.asks) + time.Second)
				for i := range want {
					want[i] = fmt.Sprintf("1 leaders_apart waits after %s", time.Duration(i+1)*(core.GatherAfter+tc.asks))
				}
				if got := r.done(); !slices.Equal(got, want) {
					t.Fatalf("n2 has done %q, want %q", got, want)
				}
				if m.leaders()[1] != "n2" {
					t.Fatal("the group has moved")
				}
				if n := strings.Count(r.said(), "event="+eventHandoverWaits); n != 1 {
					t.Errorf("the log has %d lines about the group that waits:\n%s", n, r.said())
				}
				change(false)
				time.Sleep(core.GatherAfter)
				if got := r.done(); len(got) != len(want)+1 || !strings.HasPrefix(got[len(want)], "1 leaders_apart moved after 1") {
					t.Errorf("n2 has done %q", got)
				}
			})
		})
	}
}

// Each transfer that fails stops the writes of the group for a moment, so the tries
// come further and further apart.
func TestAFailedHandoverIsTriedLessAndLess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		h, r := m.handover("n2")
		watched(&h).refuses = errors.New("leadership transfer timeout")
		defer gather(t.Context(), h)()
		time.Sleep(200 * time.Second)
		want := []string{"1 leaders_apart failed after 3s", "1 leaders_apart failed after 27s", "1 leaders_apart failed after 1m15s", "1 leaders_apart failed after 2m51s"}
		if got := r.done(); !slices.Equal(got, want) {
			t.Fatalf("n2 has done %q, want %q", got, want)
		}
	})
}

// A node that hangs holds the others up for a while and not for ever, and nothing
// is said about a handover that ends because this node stops.
func TestAHandoverEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		h, r := m.handover("n2")
		watched(&h).hangs = true
		stop := gather(t.Context(), h)
		time.Sleep(core.GatherAfter + handoverTimeout + time.Second)
		if got, want := r.done(), []string{"1 leaders_apart waits after 13s"}; !slices.Equal(got, want) {
			t.Errorf("n2 has done %q, want %q", got, want)
		}
		before := r.said()
		time.Sleep(core.GatherAfter)
		stop()
		if got, log := r.done(), r.said(); len(got) != 1 || log != before {
			t.Errorf("n2 has stopped in a handover: %q, and the log says %s", got, log)
		}
	})
}
