package membership

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/osvaldoandrade/codeq/internal/core/membership"
)

const stops = "shutdown"

func TestANodeThatStopsHandsItsGroupsOver(t *testing.T) {
	t.Parallel()
	hangs := func(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() }
	for _, tc := range []struct {
		name    string
		voters  int
		leaders []string
		stops   string
		// change happens before the node stops.
		change func(m *model, h *Handover)
		// after are the leaders then, and to who has taken groups over.
		after, to []string
		kept      []int
		// why is in the reason for the ones it keeps.
		why string
	}{
		{
			name: "to the leader of the first group", voters: 3, leaders: []string{"n3", "n2", "n2"}, stops: "n2",
			after: []string{"n3", "n3", "n3"}, to: []string{"n3"},
		},
		{
			name: "all to one node when it leads the first group itself", voters: 3, leaders: []string{"n1", "n3", "n1"}, stops: "n1",
			after: []string{"n2", "n3", "n2"}, to: []string{"n2"},
		},
		{
			name: "to the next node what the best one cannot take", voters: 3, leaders: []string{"n1", "n2", "n2"}, stops: "n2",
			change: func(m *model, _ *Handover) { m.groups[2].server("n1").Voter = false; m.replicate() },
			after:  []string{"n1", "n1", "n3"}, to: []string{"n1", "n3"},
		},
		{
			name: "past a node that stops too", voters: 3, leaders: []string{"n1", "n2"}, stops: "n2",
			change: func(_ *model, h *Handover) {
				h.Ready = func(_ context.Context, node string) error {
					if node == "n1" {
						return errShutsDown
					}
					return nil
				}
			},
			after: []string{"n1", "n3"}, to: []string{"n3"},
		},
		{
			name: "nothing without another node", voters: 1, leaders: []string{"n1", "n1"}, stops: "n1",
			after: []string{"n1", "n1"}, kept: []int{0, 1}, why: "no other member votes and answers",
		},
		{
			name: "nothing when nobody is ready in time", voters: 3, leaders: []string{"n1", "n1"}, stops: "n1",
			change: func(_ *model, h *Handover) { h.Ready = hangs },
			after:  []string{"n1", "n1"}, kept: []int{0, 1}, why: context.DeadlineExceeded.Error(),
		},
		{name: "nothing when it leads none", voters: 3, leaders: []string{"n1"}, stops: "n2", after: []string{"n1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newModel(t, tc.voters, tc.leaders...)
				h, r := m.handover(tc.stops)
				if tc.change != nil {
					m.mu.Lock()
					tc.change(m, &h)
					m.mu.Unlock()
				}
				const within = 3 * time.Second
				ctx, cancel := context.WithTimeout(t.Context(), within)
				defer cancel()
				left := h.Leave(ctx, stops)
				if got := m.leaders(); !slices.Equal(got, tc.after) {
					t.Errorf("the leaders are %q, want %q", got, tc.after)
				}
				moved := 0
				for group, leader := range tc.after {
					if tc.leaders[group] != leader {
						moved++
					}
				}
				if !slices.Equal(left.To, tc.to) || left.Moved != moved || !slices.Equal(left.Kept, tc.kept) {
					t.Errorf("it says %+v, want %d groups to %q and %v kept", left, moved, tc.to, tc.kept)
				}
				if why := fmt.Sprint(left.Why); (left.Why == nil) != (tc.why == "") || !strings.Contains(why, tc.why) {
					t.Errorf("it keeps them because of %q, want %q", why, tc.why)
				}
				if took := time.Since(r.began); took > within {
					t.Errorf("it took %s", took)
				}
			})
		})
	}
}

func TestADeadNodeHandsNothingOver(t *testing.T) {
	t.Parallel()
	m := newModel(t, 3, "n1")
	h, _ := m.handover("n1")
	m.kill("n1")
	if left := h.Leave(t.Context(), stops); !errors.Is(left.Why, errDead) || left.Moved != 0 {
		t.Errorf("it says %+v, want %v", left, errDead)
	}
}

// electing are the groups of a node that loses a group while it hands it over: the
// transfer has not arrived, and the others elect somebody.
type electing struct{ modelGroups }

func (e electing) Take(ctx context.Context, group int, step core.Step) (core.Group, error) {
	if step.Action != core.Transfer {
		return e.modelGroups.Take(ctx, group, step)
	}
	e.m.mu.Lock()
	defer e.m.mu.Unlock()
	e.m.groups[group].leader = ""
	return core.Group{}, &core.NotTakenError{Group: group, Cause: errNoQuorum}
}

func TestAGroupThatIsLostOnTheWayIsNotKept(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1")
		h, r := m.handover("n1")
		h.Groups = electing{h.Groups.(modelGroups)}
		if left := h.Leave(t.Context(), stops); left.Moved != 0 || len(left.Kept) != 0 || left.Why != nil {
			t.Errorf("it says %+v", left)
		}
		if got := r.done(); !slices.Equal(got, []string{"0 shutdown failed after 0s"}) {
			t.Errorf("it has counted %q", got)
		}
	})
}
