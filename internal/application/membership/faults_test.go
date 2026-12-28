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
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// An operation on a cluster of three shard groups, two of which another node
// leads than the one that directs the change.
type exercise struct {
	name  string
	begin func(t *testing.T) *model
	run   func(ctx context.Context, s *Service, force bool) (core.Outcome, error)
	// ended checks the cluster after the operation.
	ended func(m *model, when string)
}

func adding() exercise {
	return exercise{
		name: "add n5",
		begin: func(t *testing.T) *model {
			t.Helper()
			return newModel(t, 4, "n1", "n2", "n3")
		},
		run: func(ctx context.Context, s *Service, _ bool) (core.Outcome, error) {
			return s.Add(ctx, newMember("n5"), "ops", time.Minute)
		},
		ended: func(m *model, when string) {
			m.t.Helper()
			m.expect(when, "n1", "n2", "n3", "n4", "n5")
			if m.records["n5"] != newMember("n5") {
				m.t.Errorf("%s: the records are %v and n5 is a member", when, m.records)
			}
		},
	}
}

func removing() exercise {
	return exercise{
		name: "remove n5",
		begin: func(t *testing.T) *model {
			t.Helper()
			m := newModel(t, 4, "n1", "n2", "n1")
			add := adding()
			if _, err := add.run(t.Context(), m.on("n1"), false); err != nil {
				t.Fatal(err)
			}
			add.ended(m, "at the start")
			// The node that leaves has to give up the leadership of a group.
			m.groups[2].leader = "n5"
			return m
		},
		run: func(ctx context.Context, s *Service, force bool) (core.Outcome, error) {
			return s.Remove(ctx, "n5", "ops", force)
		},
		ended: func(m *model, when string) {
			m.t.Helper()
			m.expect(when, "n1", "n2", "n3", "n4")
			if _, found := m.records["n5"]; found {
				m.t.Errorf("%s: the records are %v and n5 is no member", when, m.records)
			}
		},
	}
}

// The node that directs the changes is the one that leaves.
func leaving() exercise {
	return exercise{
		name: "remove n1",
		begin: func(t *testing.T) *model {
			t.Helper()
			return newModel(t, 4, "n1", "n2", "n1")
		},
		run: func(ctx context.Context, s *Service, force bool) (core.Outcome, error) {
			return s.Remove(ctx, "n1", "ops", force)
		},
		ended: func(m *model, when string) {
			m.t.Helper()
			m.expect(when, "n2", "n3", "n4")
		},
	}
}

func transferring() exercise {
	return exercise{
		name: "transfer to n3",
		begin: func(t *testing.T) *model {
			t.Helper()
			return newModel(t, 4, "n1", "n2", "n4")
		},
		run: func(ctx context.Context, s *Service, _ bool) (core.Outcome, error) {
			return s.Transfer(ctx, "n3", "ops")
		},
		ended: func(m *model, when string) {
			m.t.Helper()
			if got := m.leaders(); !slices.Equal(got, []string{"n3", "n3", "n3"}) {
				m.t.Errorf("%s: the leaders are %q", when, got)
			}
		},
	}
}

// fault is something that goes wrong at one call of an operation.
type fault struct {
	name string
	goes func(c *caller, effect func() error) error
	// ends says that the operation cannot get over it, and down that a member is
	// gone after it.
	ends, down bool
}

var faults = []fault{
	{name: "the process dies before", ends: true, down: true, goes: func(c *caller, _ func() error) error {
		c.m.kill(c.node)
		return errDead
	}},
	{name: "the process dies after", ends: true, down: true, goes: func(c *caller, effect func() error) error {
		_ = effect()
		c.m.kill(c.node)
		return errDead
	}},
	{name: "the process dies and starts again", ends: true, down: true, goes: func(c *caller, _ func() error) error {
		c.m.kill(c.node)
		time.AfterFunc(time.Second, func() { c.m.restart(c.node) })
		return errDead
	}},
	{name: "the leader of another group dies before", down: true, goes: func(c *caller, effect func() error) error {
		c.m.kill("n2")
		return effect()
	}},
	{name: "the leader of another group dies after", down: true, goes: func(c *caller, effect func() error) error {
		err := effect()
		c.m.kill("n2")
		return err
	}},
	{name: "the leader of another group loses its data before", down: true, goes: func(c *caller, effect func() error) error {
		c.m.lose("n2")
		return effect()
	}},
	{name: "the leader of another group loses its data after", down: true, goes: func(c *caller, effect func() error) error {
		err := effect()
		c.m.lose("n2")
		return err
	}},
	{name: "the call fails", goes: func(*caller, func() error) error {
		return domain.ErrLeaderUnavailable.Withf("connection refused")
	}},
	{name: "the answer is lost", goes: func(_ *caller, effect func() error) error {
		if err := effect(); err != nil {
			return err
		}
		return errNoAnswer
	}},
	{name: "the first group gets another leader before", goes: func(c *caller, effect func() error) error {
		c.m.move(0)
		return effect()
	}},
	{name: "the first group gets another leader after", goes: func(c *caller, effect func() error) error {
		err := effect()
		c.m.move(0)
		return err
	}},
	{name: "the last group gets another leader before", goes: func(c *caller, effect func() error) error {
		c.m.move(2)
		return effect()
	}},
	{name: "the last group gets another leader after", goes: func(c *caller, effect func() error) error {
		err := effect()
		c.m.move(2)
		return err
	}},
	{name: "the last group is handed to the leader of the first before", goes: func(c *caller, effect func() error) error {
		c.m.handOver(2)
		return effect()
	}},
	{name: "the last group is handed to the leader of the first after", goes: func(c *caller, effect func() error) error {
		err := effect()
		c.m.handOver(2)
		return err
	}},
	{name: "the last group has no leader for a while", goes: func(c *caller, effect func() error) error {
		c.m.mu.Lock()
		c.m.groups[2].leader = ""
		c.m.mu.Unlock()
		time.AfterFunc(3*time.Second, func() { c.m.move(2) })
		return effect()
	}},
	{name: "every group gets another leader", goes: func(c *caller, effect func() error) error {
		for i := range c.m.groups {
			c.m.move(i)
		}
		return effect()
	}},
}

// atEveryCall runs an operation again and again on a new cluster, with a fault
// at its first call, then at its second and so on, until it has ended before
// that. then gets the cluster as each run has left it.
func atEveryCall(t *testing.T, e exercise, f fault, then func(m *model, what string, err error)) {
	t.Helper()
	for at, last := 1, false; !last; at++ {
		synctest.Test(t, func(t *testing.T) {
			m := e.begin(t)
			c := &caller{m: m, node: m.leaders()[0], at: at, goes: f.goes}
			_, err := e.run(t.Context(), c.service(), false)
			if last = len(c.calls) < at; last {
				if err != nil || at < 10 {
					t.Errorf("%s without a fault: %v after %d calls", e.name, err, len(c.calls))
				}
				return
			}
			what := fmt.Sprintf("%s, %s call %d (%s)", e.name, f.name, at, c.calls[at-1])
			then(m, what, err)
			if t.Failed() {
				t.Fatalf("%s: the calls were\n%s", what, strings.Join(c.calls, "\n"))
			}
		})
	}
}

// again runs an operation on whoever leads the first group by now. While a
// member is down a removal can need force.
func (m *model) again(e exercise, what string, down bool) {
	m.t.Helper()
	leader := m.leaders()[0]
	_, err := e.run(m.t.Context(), m.on(leader), false)
	var quorum *core.QuorumError
	if down && errors.As(err, &quorum) && quorum.Forceable {
		_, err = e.run(m.t.Context(), m.on(leader), true)
	}
	if err != nil {
		m.t.Errorf("%s: %s on %s fails: %v", what, e.name, leader, err)
		return
	}
	e.ended(m, what)
	// Once more, and there is nothing left to do.
	if outcome, err := e.run(m.t.Context(), m.on(m.leaders()[0]), down); err != nil || outcome.Changed || outcome.Groups != 3 {
		m.t.Errorf("%s: %s once more: %+v, %v", what, e.name, outcome, err)
	}
}

// Whatever goes wrong at whatever moment, the same request finishes the
// operation. The model checks after every single step that the cluster is in a
// state that can last.
func TestAnOperationCanBeRepeatedAfterAnyFault(t *testing.T) {
	t.Parallel()
	for _, e := range []exercise{adding(), removing(), leaving(), transferring()} {
		for _, f := range faults {
			atEveryCall(t, e, f, func(m *model, what string, err error) {
				if err == nil {
					// It has got over the fault by itself, or it was done already and
					// only the audit record was not handed on.
					if f.ends && !strings.Contains(what, handOnCall) {
						m.t.Errorf("%s: it succeeds", what)
					}
					if e.name != transferring().name {
						e.ended(m, what)
					}
				}
				m.again(e, what, f.down)
			})
		}
	}
}

// An add that was given up is taken back by a removal, and the other way round.
func TestAnOperationCanBeTakenBackAfterAnyFault(t *testing.T) {
	t.Parallel()
	for _, pair := range [][2]exercise{{adding(), removing()}, {removing(), adding()}} {
		for _, f := range faults {
			atEveryCall(t, pair[0], f, func(m *model, what string, _ error) { m.again(pair[1], what, f.down) })
		}
	}
}

// A node that has lost the leadership without noticing does no harm to what the
// next one does, whether that is the same or the opposite. Its last call takes
// effect long after the other has finished.
func TestAnOperationThatIsOvertakenChangesNothing(t *testing.T) {
	t.Parallel()
	for _, first := range []exercise{adding(), removing()} {
		for _, second := range []exercise{adding(), removing()} {
			overtaken := fault{name: "overtaken by " + second.name + " at", goes: func(c *caller, effect func() error) error {
				c.m.move(0)
				c.m.again(second, "overtaking "+first.name, false)
				return effect()
			}}
			atEveryCall(t, first, overtaken, func(m *model, what string, err error) {
				second.ended(m, what)
				if err == nil && first.name != second.name {
					m.t.Errorf("%s: it reports success", what)
				}
			})
		}
	}
}

// Another add that has died is no obstacle for the member that is added next.
func TestTwoMembersAreAddedOneAfterTheOther(t *testing.T) {
	t.Parallel()
	died := fault{name: "the process dies before", goes: faults[0].goes}
	atEveryCall(t, adding(), died, func(m *model, what string, _ error) {
		m.start("n6", 3).joining = true
		leader := m.leaders()[0]
		if _, err := m.on(leader).Add(m.t.Context(), newMember("n6"), "ops", time.Minute); err != nil {
			m.t.Errorf("%s: adding n6 on %s fails: %v", what, leader, err)
		}
	})
}
