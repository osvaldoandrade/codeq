package membership

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/osvaldoandrade/codeq/internal/core/membership"
)

var errShutsDown = errors.New("it is shutting down")

// ready is what a node of the model says when it is asked whether it serves.
func (m *model) ready(_ context.Context, node string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.nodes[node].down {
		return errDead
	}
	return nil
}

// record keeps what the handovers of a node report.
type record struct {
	began time.Time

	mu       sync.Mutex
	outcomes []string
	log      bytes.Buffer
}

func (r *record) count(group int, reason, outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outcomes = append(r.outcomes, fmt.Sprintf("%d %s %s after %s", group, reason, outcome, time.Since(r.began)))
}

func (r *record) done() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.outcomes)
}

// Write takes a line of the log, and said returns all of them.
func (r *record) Write(line []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.log.Write(line)
}

func (r *record) said() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.log.String()
}

// handover returns the Handover of a node, and what it reports from now on.
func (m *model) handover(node string) (Handover, *record) {
	r := &record{began: time.Now()}
	return Handover{
		Groups: modelGroups{&caller{m: m, node: node}}, Ready: m.ready,
		Count: r.count, Logger: slog.New(slog.NewTextHandler(r, nil)),
	}, r
}

// handOver has the leader of a group give it to the leader of the first one, if
// that can take it.
func (m *model) handOver(group int) {
	leaders := m.leaders()
	if from, to := leaders[group], leaders[0]; from != "" && to != "" && from != to {
		h, _ := m.handover(from)
		_ = h.Give(m.t.Context(), group, to, forATest)
	}
}

const forATest = "for_a_test"

// steps are the groups of a node that notes what it is asked to do.
type steps struct {
	modelGroups
	taken []core.Action
	// refuses, when set, is why no transfer arrives.
	refuses error
	// hangs has every step wait until its caller gives up.
	hangs bool
}

func (s *steps) Take(ctx context.Context, group int, step core.Step) (core.Group, error) {
	s.taken = append(s.taken, step.Action)
	if s.hangs {
		<-ctx.Done()
		return core.Group{}, ctx.Err()
	}
	if step.Action == core.Transfer && s.refuses != nil {
		return core.Group{}, &core.NotTakenError{Group: group, Cause: s.refuses}
	}
	return s.modelGroups.Take(ctx, group, step)
}

func watched(h *Handover) *steps {
	s := &steps{modelGroups: h.Groups.(modelGroups)}
	h.Groups = s
	return s
}

func TestAHandoverGivesOneGroupAway(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2", "n2")
		h, r := m.handover("n2")
		if err := h.Give(t.Context(), 1, "n3", forATest); err != nil {
			t.Fatal(err)
		}
		if got := m.leaders(); !slices.Equal(got, []string{"n1", "n3", "n2"}) {
			t.Fatalf("the leaders are %q", got)
		}
		if got := r.done(); !slices.Equal(got, []string{"1 for_a_test moved after 0s"}) {
			t.Errorf("it has counted %q", got)
		}
		if log := r.said(); !strings.Contains(log, "level=INFO") || !strings.Contains(log, "shard=1 to=n3 reason=for_a_test event="+eventHandedOver) {
			t.Errorf("the log says %s", log)
		}
	})
}

// A transfer that cannot arrive would stop the writes of the group, so none is tried.
func TestAHandoverLooksFirst(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(m *model, h *Handover){
		"the node gets no log":    func(m *model, _ *Handover) { m.nodes["n1"].deaf = true },
		"the node does not vote":  func(m *model, _ *Handover) { m.groups[1].server("n1").Voter = false; m.replicate() },
		"the node is gone":        func(m *model, _ *Handover) { m.nodes["n1"].down = true },
		"the node shuts down":     func(_ *model, h *Handover) { h.Ready = func(context.Context, string) error { return errShutsDown } },
		"another node leads this": func(m *model, h *Handover) { h.Groups = modelGroups{&caller{m: m, node: "n3"}} },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newModel(t, 3, "n1", "n2")
				h, r := m.handover("n2")
				m.mu.Lock()
				change(m, &h)
				m.mu.Unlock()
				s := watched(&h)
				err := h.Give(t.Context(), 1, "n1", forATest)
				var unfit *UnfitError
				if !errors.As(err, &unfit) || unfit.Cause == nil || !errors.Is(err, unfit.Cause) || err.Error() != unfit.Cause.Error() {
					t.Fatalf("error = %v, want an UnfitError with its cause", err)
				}
				if slices.Contains(s.taken, core.Transfer) || m.leaders()[1] != "n2" {
					t.Errorf("it has tried %q, and %s leads the group", s.taken, m.leaders()[1])
				}
				if got := r.done(); len(got) != 1 || !strings.HasPrefix(got[0], "1 for_a_test waits after ") || r.said() != "" {
					t.Errorf("it has counted %q and logged %q", got, r.said())
				}
			})
		})
	}
}

// While a node takes over one group it is not ready for a moment. That does not keep
// another group from it.
func TestAHandoverAsksForAMoment(t *testing.T) {
	t.Parallel()
	for unready, moves := range map[time.Duration]bool{readyWithin / 2: true, 2 * readyWithin: false} {
		synctest.Test(t, func(t *testing.T) {
			m := newModel(t, 3, "n1", "n2")
			h, _ := m.handover("n2")
			asked := time.Now()
			h.Ready = func(context.Context, string) error {
				if time.Since(asked) < unready {
					return errShutsDown
				}
				return nil
			}
			err := h.Give(t.Context(), 1, "n1", forATest)
			if took := time.Since(asked); moves != (err == nil) || !moves && !errors.Is(err, errShutsDown) || took > readyWithin {
				t.Errorf("the node is not ready for %s: %v after %s", unready, err, took)
			}
		})
	}
}

func TestAHandoverThatDoesNotArrive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		h, r := m.handover("n2")
		watched(&h).refuses = errors.New("leadership transfer timeout")
		err := h.Give(t.Context(), 1, "n1", forATest)
		var (
			unfit    *UnfitError
			notTaken *core.NotTakenError
		)
		if errors.As(err, &unfit) || !errors.As(err, &notTaken) {
			t.Fatalf("error = %v, want that of the transfer", err)
		}
		if got := r.done(); !slices.Equal(got, []string{"1 for_a_test failed after 0s"}) {
			t.Errorf("it has counted %q", got)
		}
		if log := r.said(); !strings.Contains(log, "level=WARN") || !strings.Contains(log, "event="+eventHandoverFailed) || !strings.Contains(log, "leadership transfer timeout") {
			t.Errorf("the log says %s", log)
		}
	})
}

// A caller that gives up has learned nothing about the other node. One whose time is
// over has: the node did not answer.
func TestAHandoverThatIsGivenUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		h, r := m.handover("n2")
		h.Ready = func(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() }
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(readyWithin/2, cancel)
		if err := h.Give(ctx, 1, "n1", forATest); !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v", err)
		}
		if got := r.done(); len(got) != 0 || r.said() != "" {
			t.Errorf("it has counted %q and logged %q", got, r.said())
		}
		ctx, cancel = context.WithTimeout(t.Context(), readyWithin/2)
		defer cancel()
		if err := h.Give(ctx, 1, "n1", forATest); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v", err)
		}
		if got := r.done(); !slices.Equal(got, []string{"1 for_a_test waits after 1s"}) {
			t.Errorf("it has counted %q", got)
		}
	})
}
