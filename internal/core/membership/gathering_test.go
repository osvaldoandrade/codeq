package membership

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

// watch is a node that looks at the leaders once a second, from the second 0 on.
type watch struct {
	t *testing.T
	*Gathering
	start, now time.Time
	leaders    []Leadership
}

// newWatch returns the watch of a node. leaders names who leads each group.
func newWatch(t *testing.T, self string, leaders ...string) *watch {
	t.Helper()
	start := time.Unix(1_800_000_000, 0)
	w := &watch{t: t, Gathering: NewGathering(self, GatherAfter), start: start, now: start, leaders: make([]Leadership, len(leaders))}
	for group, id := range leaders {
		w.elect(group, id)
	}
	w.See(w.now, w.leaders)
	return w
}

// elect gives a group another leader, or none, in the second that begins.
func (w *watch) elect(group int, id string) {
	w.leaders[group] = Leadership{Leader: id, Term: w.leaders[group].Term + 1}
}

// second returns the second it is.
func (w *watch) second() int { return int(w.now.Sub(w.start) / time.Second) }

// next waits until a group is due and returns it. It fails the test when that is
// not in the second that the test wants, and to the node.
func (w *watch) next(second int, to string) int {
	w.t.Helper()
	for w.second() <= second {
		w.See(w.now, w.leaders)
		if group, target, due := w.Next(w.now); due {
			if w.second() != second || target != to {
				w.t.Fatalf("group %d is to move to %s in second %d, want %s in second %d", group, target, w.second(), to, second)
			}
			return group
		}
		w.now = w.now.Add(time.Second)
	}
	w.t.Fatalf("no group has moved by second %d", second)
	return 0
}

// quiet fails the test when a group is due before a second has passed.
func (w *watch) quiet(until int) {
	w.t.Helper()
	for ; w.second() <= until; w.now = w.now.Add(time.Second) {
		w.See(w.now, w.leaders)
		if group, to, due := w.Next(w.now); due {
			w.t.Fatalf("group %d is to move to %s in second %d, want none until %d", group, to, w.second(), until)
		}
	}
}

// moved hands a group over.
func (w *watch) moved(group int, to string) {
	w.elect(group, to)
	w.See(w.now, w.leaders)
	w.Tried(w.now, group, to, false)
}

func TestANodeHandsItsGroupsToTheLeaderOfTheFirst(t *testing.T) {
	w := newWatch(t, "n2", "n1", "n2", "n1", "n2")
	for _, want := range []int{1, 3} {
		if group := w.next(10, "n1"); group != want {
			t.Fatalf("group %d moves, want %d", group, want)
		}
		w.moved(want, "n1")
	}
	w.quiet(10_000)
}

func TestNobodyElseHandsAGroupOver(t *testing.T) {
	for name, w := range map[string]*watch{
		"the leader of the first group":            newWatch(t, "n1", "n1", "n2", "n1", "n2"),
		"a node that leads nothing":                newWatch(t, "n3", "n1", "n2", "n1", "n2"),
		"a node that knows no leader of the first": newWatch(t, "n2", "", "n2", "n1", "n2"),
		"a node that leads every group":            newWatch(t, "n1", "n1", "n1"),
	} {
		t.Run(name, func(t *testing.T) {
			w.t = t
			w.quiet(1_000)
		})
	}
	if _, _, due := NewGathering("n1", GatherAfter).Next(time.Now()); due {
		t.Fatal("a node that has not looked yet hands a group over")
	}
}

// The wait begins again with every change of the two leaders that matter: the one
// of the first group, and the one of the group itself.
func TestTheWaitBeginsWithTheLastChange(t *testing.T) {
	w := newWatch(t, "n2", "n1", "n2", "n3")
	w.quiet(5)
	w.elect(2, "n2")
	if group := w.next(10, "n1"); group != 1 {
		t.Fatalf("group %d moves, want 1", group)
	}
	w.elect(0, "n3")
	if group := w.next(20, "n3"); group != 1 {
		t.Fatalf("group %d moves, want 1", group)
	}
	// The same node, elected again, is a new leader.
	w.elect(0, "n3")
	w.next(30, "n3")
}

// A group that its new leader loses again waits twice as long each time, whichever
// node leads it in between, and moves at once to another node.
func TestALostGroupWaitsLonger(t *testing.T) {
	w := newWatch(t, "n2", "n1", "n2")
	begin := 0
	for _, wait := range []int{10, 20, 40, 80, 160, 320, 600, 600} {
		group := w.next(begin+wait, "n1")
		w.moved(group, "n1")
		begin = w.second() + 3
		w.quiet(begin - 1)
		w.elect(group, "n3") // n1 loses it, and n2 gets it a second later
		w.quiet(begin)
		w.elect(group, "n2")
		begin++
	}
	w.quiet(begin + 100)
	w.elect(0, "n3")
	w.next(begin+111, "n3")
}

func TestASetbackCountsForAnHour(t *testing.T) {
	w := newWatch(t, "n2", "n1", "n2")
	group := w.next(10, "n1")
	w.moved(group, "n1")
	w.quiet(20)
	w.elect(group, "n2")
	group = w.next(21+20, "n1")
	w.moved(group, "n1")
	w.quiet(4_000)
	w.elect(group, "n2")
	// The setback of second 21 is forgotten, and the new one counts.
	w.next(4_001+20, "n1")
}

// A node that loses a group, and the first one much later, has lost both for
// reasons of their own. It is still the node that could not keep the group.
func TestASetbackOutlastsTheLeaderOfTheFirst(t *testing.T) {
	w := newWatch(t, "n2", "n1", "n2")
	group := w.next(10, "n1")
	w.moved(group, "n1")
	w.quiet(20)
	w.elect(group, "n2")
	w.quiet(35)
	w.elect(0, "n3")
	w.quiet(36)
	w.elect(0, "n1")
	w.next(37+20, "n1")
}

// A node that dies loses the first group too, sooner or later than the others. When
// it has come back and leads the first group again, nothing is held against it.
func TestAFailoverIsNoSetback(t *testing.T) {
	for name, order := range map[string][2]int{"the first group elects first": {0, 1}, "the first group elects last": {1, 0}} {
		t.Run(name, func(t *testing.T) {
			w := newWatch(t, "n2", "n1", "n1")
			w.quiet(20)
			leaders := [2]string{"n3", "n2"}
			for _, group := range order {
				w.elect(group, "")
				w.quiet(w.second())
				w.elect(group, leaders[group])
				w.quiet(w.second())
			}
			w.elect(0, "n1")
			w.next(w.second()+10, "n1")
		})
	}
}

// A try that fails has stopped the writes of the group, so the next one waits
// longer. A node that was not fit to lead was not even tried.
func TestATryThatFails(t *testing.T) {
	w := newWatch(t, "n2", "n1", "n2")
	for _, second := range []int{10, 20, 30} {
		w.Tried(w.now, w.next(second, "n1"), "n1", false)
	}
	w.Tried(w.now, w.next(40, "n1"), "n1", true)
	w.Tried(w.now, w.next(60, "n1"), "n1", true)
	w.Tried(w.now, w.next(100, "n1"), "n1", false)
	w.next(140, "n1")
}

// simulated is a cluster in which every node decides for itself, once a second.
type simulated struct {
	nodes   []*watch
	up      []bool
	leaders []Leadership
	random  *rand.Rand
	// moves counts the groups that were handed over.
	moves int
}

func newSimulated(t *testing.T, seed uint64, nodes, groups int) *simulated {
	t.Helper()
	s := &simulated{leaders: make([]Leadership, groups), random: rand.New(rand.NewPCG(seed, 882))}
	for i := range nodes {
		s.nodes, s.up = append(s.nodes, newWatch(t, fmt.Sprintf("n%d", i+1), make([]string, groups)...)), append(s.up, true)
	}
	for group := range groups {
		s.elect(group)
	}
	return s
}

// elect gives a group a leader among the nodes that are up.
func (s *simulated) elect(group int) {
	for {
		if i := s.random.IntN(len(s.nodes)); s.up[i] {
			s.leaders[group] = Leadership{Leader: s.nodes[i].self, Term: s.leaders[group].Term + 1}
			return
		}
	}
}

// second lets every node look and act once.
func (s *simulated) second() {
	for i, w := range s.nodes {
		w.now = w.now.Add(time.Second)
		if !s.up[i] {
			continue
		}
		w.See(w.now, s.leaders)
		for {
			group, to, due := w.Next(w.now)
			if !due {
				break
			}
			fit := s.up[to[1]-'1']
			if fit {
				s.leaders[group] = Leadership{Leader: to, Term: s.leaders[group].Term + 1}
				s.moves++
				w.See(w.now, s.leaders)
			}
			w.Tried(w.now, group, to, false)
		}
	}
}

// stop takes a node down. Its groups elect other leaders.
func (s *simulated) stop(i int) {
	s.up[i] = false
	for group, l := range s.leaders {
		if l.Leader == s.nodes[i].self {
			s.elect(group)
		}
	}
}

// start brings a node back, with nothing in its memory.
func (s *simulated) start(i int) {
	s.up[i] = true
	s.nodes[i].Gathering = NewGathering(s.nodes[i].self, GatherAfter)
}

func (s *simulated) together() bool {
	for _, l := range s.leaders {
		if l.Leader != s.leaders[0].Leader {
			return false
		}
	}
	return true
}

// Whatever nodes come and go, the leaders are together eleven seconds after the
// last of them, and no group has moved more often than its leader or the one of the
// first group has changed.
func TestNodesComeAndGo(t *testing.T) {
	for seed := range uint64(200) {
		s := newSimulated(t, seed, 3+int(seed%2)*2, 1+int(seed%5))
		changes := len(s.leaders)
		for range 20 {
			i := s.random.IntN(len(s.nodes))
			if s.up[i] {
				if up := s.count(); up-1 <= len(s.nodes)/2 {
					continue
				}
				s.stop(i)
				changes += len(s.leaders)
			} else {
				s.start(i)
			}
			for range s.random.IntN(30) {
				s.second()
			}
		}
		for range 11 {
			s.second()
		}
		if !s.together() {
			t.Fatalf("seed %d: the leaders are apart: %+v", seed, s.leaders)
		}
		if s.moves > changes {
			t.Fatalf("seed %d: %d moves for %d changes", seed, s.moves, changes)
		}
	}
}

func (s *simulated) count() int {
	n := 0
	for _, up := range s.up {
		if up {
			n++
		}
	}
	return n
}

// A leader of the first group that cannot keep the others gets each of them seven
// times in the first half hour, and then once in ten minutes.
func TestALeaderThatLosesItsGroups(t *testing.T) {
	s := newSimulated(t, 1, 3, 4)
	s.leaders[0] = Leadership{Leader: "n1", Term: 1}
	const others = 3
	count := func(seconds int) int {
		before := s.moves
		for range seconds {
			s.second()
			for group := 1; group <= others; group++ {
				for s.leaders[group].Leader == "n1" && s.random.IntN(3) == 0 {
					s.elect(group)
				}
			}
		}
		return s.moves - before
	}
	if n := count(30 * 60); n < 3*others || n > 8*others {
		t.Errorf("%d moves of %d groups in the first half hour", n, others)
	}
	if n := count(60 * 60); n > 7*others {
		t.Errorf("%d moves of %d groups in the hour after", n, others)
	}
}
