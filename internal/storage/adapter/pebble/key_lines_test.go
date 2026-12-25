package pebble

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
)

// lineModel drives the lines of one priority without a database. stored is what
// the store would have: the key of the task behind every ready entry.
type lineModel struct {
	*lineQueue
	t       *testing.T
	all     atomic.Int64
	stored  map[uint64]string
	taken   []uint64 // may come back
	names   map[uint64]string
	queued  int // the hints of the hint queue, which take room as well
	lastSeq uint64
	resting []*keyLine // withdrawn, as if their key had no room
}

func newLineModel(t *testing.T, hintCap, queued int) *lineModel {
	t.Helper()
	m := &lineModel{t: t, stored: map[uint64]string{}, names: map[uint64]string{}, queued: queued}
	m.lineQueue = newLineQueue(bucketRef{cmd: waitCmd, tenantID: waitTenant, prio: 4}, hintCap, &m.all)
	return m
}

func hintAt(seq uint64) lineHint {
	return lineHint{pendingHint: pendingHint{seq: seq, id: fmt.Sprint("task-", seq)}}
}

// add stores an entry of a key and publishes it.
func (m *lineModel) add(seq uint64, name string) {
	m.stored[seq], m.names[seq] = name, name
	m.join(m.line(name), hintAt(seq), m.queued)
}

func (m *lineModel) create(name string) uint64 {
	m.lastSeq++
	m.add(m.lastSeq, name)
	return m.lastSeq
}

// read is one slice of at most size entries, for the line that has run dry.
func (m *lineModel) read(line *keyLine, size int) {
	from, to := line.left, uint64(0)
	m.beginRead(from)
	for _, seq := range slices.Sorted(maps.Keys(m.stored)) {
		if seq < from {
			continue
		}
		if size == 0 || !m.feed(m.stored[seq], hintAt(seq), m.queued) {
			to = seq
			break
		}
		size--
	}
	m.endRead(to)
}

// take is a claim: it returns the task that goes next, and 0 when no line has a
// turn. It checks that no earlier one of its key is ready.
func (m *lineModel) take(size int) uint64 {
	for {
		line := m.next()
		if line == nil {
			return 0
		}
		if line.hints.len() == 0 {
			m.read(line, size)
			continue
		}
		name := line.ref.name
		seq := m.takeFirst(line).seq
		if m.stored[seq] == "" {
			continue // the task is gone
		}
		for earlier, key := range m.stored {
			if key == name && earlier < seq {
				m.t.Fatalf("task %d of %s goes before task %d", seq, name, earlier)
			}
		}
		delete(m.stored, seq)
		return seq
	}
}

// check holds the lines against what key_lines.go promises.
func (m *lineModel) check() {
	m.t.Helper()
	for seq, name := range m.stored {
		line := m.lines[name]
		if line == nil {
			m.t.Fatalf("%s has a task and no line", name)
		}
		if _, has := line.hints.find(hintAt(seq)); !has && (line.left == 0 || seq < line.left) {
			m.t.Fatalf("task %d of %s has no hint, and its line reads from %d", seq, name, line.left)
		}
	}
	parked, turns := 0, 0
	for name, line := range m.lines {
		hints := line.hints.all()
		if !slices.IsSortedFunc(hints, lineHint.compare) || len(slices.Compact(slices.Clone(hints))) != len(hints) {
			m.t.Fatalf("the hints of %s are not in order: %v", name, hints)
		}
		if n := len(hints); n > 0 && line.left != 0 && hints[n-1].seq >= line.left {
			m.t.Fatalf("%s has hint %d and reads from %d", name, hints[n-1].seq, line.left)
		}
		if _, lacks := m.lacking[line]; lacks != (line.left != 0) || (!lacks && len(hints) == 0) {
			m.t.Fatalf("%s has %d hints, reads from %d and is lacking: %v", name, len(hints), line.left, lacks)
		}
		parked += len(hints)
		if line.turn == noTurn {
			continue
		}
		turns++
		if m.turns[line.turn] != line || (line.turn > 0 && m.turns.Less(line.turn, (line.turn-1)/2)) {
			m.t.Fatalf("%s is in the wrong place among the turns", name)
		}
	}
	if turns != len(m.turns) {
		m.t.Fatalf("%d lines have a turn and %d are among the turns", turns, len(m.turns))
	}
	if parked != m.parked || int64(parked) != m.all.Load() {
		m.t.Fatalf("the lines have %d hints and count %d and %d", parked, m.parked, m.all.Load())
	}
	if most := m.hintCap/2 + len(m.lines); parked > most {
		m.t.Fatalf("%d lines hold %d hints, and at most %d are allowed", len(m.lines), parked, most)
	}
	if most := max(0, m.hintCap-m.queued) + len(m.lines); parked > most {
		m.t.Fatalf("%d lines hold %d hints next to %d in the hint queue, which leaves %d", len(m.lines), parked, m.queued, most)
	}
}

// Whatever happens to the tasks of a priority, their lines miss none of them,
// deliver those of a key in order and stay within their memory.
func TestLinesMissNoTask(t *testing.T) {
	t.Parallel()
	for run := range 40 {
		t.Run(strconv.Itoa(run), func(t *testing.T) {
			t.Parallel()
			playLines(t, uint64(run))
		})
	}
}

func playLines(t *testing.T, seed uint64) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 776))
	hintCap := []int{1, 2, 7, 20, 60, 1000}[rng.IntN(6)]
	keys, size := 1+rng.IntN(12), 1+rng.IntN(9)
	m := newLineModel(t, hintCap, rng.IntN(hintCap+1))
	for range 600 {
		m.step(rng, keys, size)
		m.check()
	}
	m.rest()
	for len(m.stored) > 0 {
		if m.take(size) == 0 {
			t.Fatalf("no line has a turn and %d tasks are ready", len(m.stored))
		}
		m.check()
	}
	if m.take(size); len(m.lines) != 0 || m.parked != 0 {
		t.Fatalf("%d lines with %d hints are left without a task", len(m.lines), m.parked)
	}
}

// step does something to the tasks that can also happen to them in a queue.
func (m *lineModel) step(rng *rand.Rand, keys, size int) {
	switch op := rng.IntN(20); {
	case op < 9:
		m.create(fmt.Sprint("k", rng.IntN(keys)))
	case op < 14:
		if seq := m.take(size); seq != 0 {
			m.taken = append(m.taken, seq)
		}
	case op < 16 && len(m.taken) > 0:
		at := rng.IntN(len(m.taken))
		seq := m.taken[at]
		m.taken = slices.Delete(m.taken, at, at+1)
		m.add(seq, m.names[seq])
	case op < 18 && len(m.stored) > 0:
		// Deleted. The hint stays behind if nobody removes it.
		seqs := slices.Sorted(maps.Keys(m.stored))
		seq := seqs[rng.IntN(len(seqs))]
		if line := m.lines[m.stored[seq]]; op == 16 {
			m.forget(line, hintAt(seq).id)
		}
		delete(m.stored, seq)
	case op == 18:
		if line := m.next(); line != nil {
			m.withdraw(line)
			m.resting = append(m.resting, line)
		}
	case op == 19:
		m.rest()
	}
}

// rest gives the withdrawn lines their turn back.
func (m *lineModel) rest() {
	for _, line := range m.resting {
		m.offer(line)
	}
	m.resting = nil
}

// A line that joins others takes its share from the one that has more, and what
// that one gives up is read back from the store.
func TestLinesShareTheirMemory(t *testing.T) {
	t.Parallel()
	m := newLineModel(t, 20, 0)
	for range 30 {
		m.create("busy")
	}
	busy := m.lines["busy"]
	if busy.hints.len() != 10 || busy.left != 11 {
		t.Fatalf("a line alone holds %d hints and reads from %d, want half of the bound", busy.hints.len(), busy.left)
	}
	for range 4 {
		m.create("late")
		m.check()
	}
	late := m.lines["late"]
	if late.hints.len() != 4 || late.left != 0 {
		t.Fatalf("the second line holds %d hints and reads from %d, want its 4", late.hints.len(), late.left)
	}
	if busy.hints.len() != 2 || busy.left != 3 {
		t.Fatalf("the first line holds %d hints and reads from %d, want half a share and the rest from there", busy.hints.len(), busy.left)
	}
	for want := uint64(1); want <= 34; want++ {
		if got := m.take(8); got != want {
			t.Fatalf("task %d came out, want %d", got, want)
		}
		m.check()
	}
}

// The lines that lack entries read them together. With 1000 keys that take turns
// in the store, one read of a slice is enough for all of them.
func TestOneReadFeedsEveryLine(t *testing.T) {
	t.Parallel()
	const keys, rounds, size = 200, 10, 400
	m := newLineModel(t, 2*keys, 0) // room for one hint per line
	for range rounds {
		for key := range keys {
			m.create(fmt.Sprint("k", key))
		}
	}
	for want := uint64(1); want <= keys*rounds; want++ {
		if got := m.take(size); got != want {
			t.Fatalf("task %d came out, want %d", got, want)
		}
	}
	if m.reads > 3*rounds {
		t.Fatalf("%d reads of %d entries for %d tasks", m.reads, size, keys*rounds)
	}
}

// A new policy gives every line a turn: its key may have room now.
func TestLinesFollowThePolicy(t *testing.T) {
	t.Parallel()
	m := newLineModel(t, 100, 0)
	for _, name := range []string{"a", "b", "c"} {
		m.create(name)
		m.withdraw(m.lines[name])
	}
	policy := keyPolicy{known: true, perKey: 2}
	if !m.hasTurn(policy) || len(m.turns) != 3 {
		t.Fatalf("%d lines have a turn under a new policy, want all 3", len(m.turns))
	}
	m.withdraw(m.lines["b"])
	if m.follow(policy); len(m.turns) != 2 {
		t.Fatal("the same policy is no news")
	}
	if m.follow(keyPolicy{}); m.policy != policy {
		t.Fatal("a policy that could not be read replaced the one that is known")
	}
	if (*lineQueue)(nil).hasTurn(policy) {
		t.Fatal("no lines have no turn")
	}
}

func TestLimitOfATask(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		policy    keyPolicy
		own, want int
	}{
		{keyPolicy{}, 0, 1},
		{keyPolicy{}, 4, 4},
		{keyPolicy{perKey: 3}, 0, 3},
		{keyPolicy{perKey: 3}, 5, 5},
		{keyPolicy{perKey: 3}, 2, 2},
		{keyPolicy{perKey: 3, ordered: true}, 0, 1},
		{keyPolicy{perKey: 3, ordered: true}, 5, 1},
	} {
		if got := tc.policy.limitOf(tc.own); got != tc.want {
			t.Errorf("a task with the limit %d under %+v may run next to %d others, want %d", tc.own, tc.policy, got-1, tc.want-1)
		}
	}
}
