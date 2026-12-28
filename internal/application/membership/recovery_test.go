package membership

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Two of three nodes are lost. The third one is told so, first of one and then
// of the other, and shows what it is going to do.
func TestLostMembersAreLeftBehind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		m.records["n3"] = newMember("n3")
		m.kill("n3")
		s, log := m.logged("n1")

		// There is a leader, and it can remove a member.
		if o, planned, err := s.RemoveLost(t.Context(), "n3", "ops"); planned || err != nil {
			t.Fatalf("with a leader: %+v, %v, %v", o, planned, err)
		}
		m.kill("n2")
		if _, planned, err := s.RemoveLost(t.Context(), "n3", "ops"); planned || err != nil {
			t.Fatalf("right after the leader is gone: %v, %v; another one may be elected", planned, err)
		}
		time.Sleep(core.LostAfter)
		for _, step := range []struct {
			lost      string
			want      core.Outcome
			all, stay []string
		}{
			{"n3", core.Outcome{ID: "n3", Groups: 2, Changed: true, Recovery: &core.Planned{}}, []string{"n3"}, []string{"n1", "n2"}},
			{"n3", core.Outcome{ID: "n3", Groups: 2, Recovery: &core.Planned{}}, []string{"n3"}, []string{"n1", "n2"}},
			{"n2", core.Outcome{ID: "n2", Groups: 2, Changed: true, Recovery: &core.Planned{}}, []string{"n2", "n3"}, []string{"n1"}},
			{"n9", core.Outcome{ID: "n9", Groups: 2}, []string{"n2", "n3"}, []string{"n1"}},
		} {
			time.Sleep(50 * time.Minute) // an order counts for an hour, and the next one renews it
			toCome := &core.Planned{Restart: "n1", Lost: step.all, Stay: step.stay}
			if step.want.Recovery != nil {
				step.want.Recovery = toCome
			}
			o, planned, err := s.RemoveLost(t.Context(), step.lost, "ops")
			if !planned || err != nil || !reflect.DeepEqual(o, step.want) {
				t.Errorf("remove %s: %+v, %v, %v; want %+v", step.lost, o, planned, err, step.want)
			}
			overview, err := s.Members(t.Context())
			if err != nil || !reflect.DeepEqual(overview.Recovery, toCome) {
				t.Errorf("after %s the overview says %+v (%v), want %+v", step.lost, overview.Recovery, err, toCome)
			}
		}
		if got := events(log); !slices.Equal(got, []string{eventRecoveryPlanned, eventRecoveryPlanned, eventRecoveryPlanned}) {
			t.Errorf("the log has %q", got)
		}

		// The others come back, and a leader writes to the log.
		m.restart("n2")
		m.mu.Lock()
		m.groups[0].last++
		m.replicate()
		m.mu.Unlock()
		if overview, err := m.on(m.leaders()[0]).Members(t.Context()); err != nil || overview.Recovery != nil {
			t.Errorf("with a leader again the overview says %+v (%v)", overview.Recovery, err)
		}
		if overview, err := s.planned(); err != nil || overview != nil {
			t.Errorf("the plan still counts: %+v (%v)", overview, err)
		}
	})
}

// A member that answers is not lost, whoever says so.
func TestAMemberThatAnswersIsNotLost(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1")
		m.kill("n3")
		m.kill("n1")
		m.nodes["n1"].down = false // it is back, and hears nobody
		time.Sleep(core.LostAfter)
		s := m.on("n1")
		_, _, err := s.RemoveLost(t.Context(), "n2", "ops")
		var refused *core.NotLostError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), "n2 cannot be left behind as a lost member: it answers at http://n2") {
			t.Fatalf("remove a member that answers: %v", err)
		}
		if _, _, err := s.RemoveLost(t.Context(), "n1", "ops"); domain.CodeOf(err) != domain.ErrMemberRefused.Code {
			t.Errorf("remove the node itself: %v", err)
		}
		if lost := m.nodes["n1"].recovery.Lost; lost != nil {
			t.Fatalf("the node is going to leave %q behind", lost)
		}
		// Nobody can be asked without an address, and the operator insists.
		s.Address = func(string) string { return "" }
		if o, planned, err := s.RemoveLost(t.Context(), "n2", "ops"); !planned || err != nil || o.Recovery == nil || o.Recovery.Restart != "n1" {
			t.Errorf("remove a member without an address: %+v, %v, %v", o, planned, err)
		}
	})
}

// What the node cannot read or write ends the request, and one change of the
// members runs at a time.
func TestARecoveryThatCannotBePlanned(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 2, "n1")
		m.kill("n2")
		time.Sleep(core.LostAfter)
		broken := errors.New("the store is closed")
		for _, part := range []string{"stalled", "recovery", "plan"} {
			s := m.on("n1")
			s.Groups = brokenPart{Groups: s.Groups, part: part, err: broken}
			if o, planned, err := s.RemoveLost(t.Context(), "n2", "ops"); !errors.Is(err, broken) || planned || o != (core.Outcome{}) {
				t.Errorf("%s fails: %+v, %v, %v", part, o, planned, err)
			}
		}
		s := m.on("n1")
		if !s.Turn.Try() {
			t.Fatal("somebody has the turn")
		}
		var busy *core.BusyError
		if _, _, err := s.RemoveLost(t.Context(), "n2", "ops"); !errors.As(err, &busy) {
			t.Errorf("during another change: %v", err)
		}
		s.Turn.End()
		if _, planned, err := s.RemoveLost(t.Context(), "n2", "ops"); err != nil || !planned {
			t.Fatalf("after all of that: %v, %v", planned, err)
		}
		for _, part := range []string{"stalled", "recovery"} {
			s := m.on("n1")
			s.Groups = brokenPart{Groups: s.Groups, part: part, err: broken}
			if _, err := s.Members(t.Context()); !errors.Is(err, broken) {
				t.Errorf("members while %s fails: %v", part, err)
			}
		}
	})
}

// A leader comes back while the request waits for its turn.
func TestAQuorumThatComesBackIsNotLost(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1")
		m.kill("n3")
		m.kill("n2")
		time.Sleep(core.LostAfter)
		s := m.on("n1")
		if !s.Turn.Try() {
			t.Fatal("somebody has the turn")
		}
		time.AfterFunc(time.Second, func() {
			m.restart("n2")
			s.Turn.End()
		})
		if o, planned, err := s.RemoveLost(t.Context(), "n3", "ops"); planned || err != nil || o != (core.Outcome{}) {
			t.Errorf("after the leader is back: %+v, %v, %v", o, planned, err)
		}
		if lost := m.nodes["n1"].recovery.Lost; lost != nil {
			t.Errorf("the node is going to leave %q behind", lost)
		}
	})
}

// brokenPart fails one of the calls that a recovery needs.
type brokenPart struct {
	Groups
	part string
	err  error
}

func (b brokenPart) Stalled() ([]core.Stalled, error) {
	if b.part == "stalled" {
		return nil, b.err
	}
	return b.Groups.Stalled()
}

func (b brokenPart) Recovery() (core.Recovery, error) {
	if b.part == "recovery" {
		return core.Recovery{}, b.err
	}
	return b.Groups.Recovery()
}

func (b brokenPart) Plan(r core.Recovery) error {
	if b.part == "plan" {
		return b.err
	}
	return b.Groups.Plan(r)
}
