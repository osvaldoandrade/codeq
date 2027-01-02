package differential

import (
	"encoding/base64"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// matcher decides whether two texts of two servers say the same. It knows what two right
// servers cannot have in common, which is what they choose by themselves: IDs, the time of
// their clock, and how the sequence numbers go on. Everything else has to be the same byte
// for byte. doc.go lists what each of these rules can hide.
type matcher struct {
	// twins has for an ID of one server the one that the other server uses for the same
	// thing, in both directions. An ID gets its twin where the two stand in the same place
	// for the first time.
	twins [2]map[string]string
	// windows are the times in which each server worked on the steps, in their order.
	windows [2][]window
	// slack is how far two times may be apart that no step has caused. It is 0 where
	// nothing happens by itself.
	slack time.Duration
	// sequences are the pairs of sequence numbers that stood in the same place, by the shard
	// that has given them: each counts for itself. shard is the one whose entry or cursor is
	// being compared.
	sequences map[string][][2]uint64
	shard     string
}

type window struct {
	op         int
	begin, end time.Time
}

func newMatcher(slack time.Duration) *matcher {
	return &matcher{twins: [2]map[string]string{{}, {}}, slack: slack, sequences: map[string][][2]uint64{}}
}

func (m *matcher) during(op int, s side, a *answer) {
	m.windows[s] = append(m.windows[s], window{op, a.begin, a.end})
}

// text compares two texts, and returns why they are not the same, or "".
func (m *matcher) text(a, b string) string {
	if a == b {
		return m.same(a)
	}
	inA, inB := tokens(a), tokens(b)
	endA, endB := 0, 0
	for i := range min(len(inA), len(inB)) {
		ownA, ownB := inA[i], inB[i]
		if a[endA:ownA.start] != b[endB:ownB.start] || ownA.kind != ownB.kind {
			break // the comparison below shows where
		}
		if why := m.token(ownA.kind, a[ownA.start:ownA.end], b[ownB.start:ownB.end]); why != "" {
			return fmt.Sprintf("%s, behind %s", why, lastOf(a[:ownA.start]))
		}
		endA, endB = ownA.end, ownB.end
	}
	if a[endA:] != b[endB:] {
		return apart(a[endA:], b[endB:])
	}
	return ""
}

// same makes each ID in a text that both servers have written its own twin. The ID of a copy is
// a hash of times, so it is the same if both clocks have shown the same microsecond.
func (m *matcher) same(text string) string {
	for _, own := range tokens(text) {
		if own.kind != uuidToken {
			continue
		}
		if why := m.ids(text[own.start:own.end], text[own.start:own.end]); why != "" {
			return why
		}
	}
	return ""
}

// apart says where two texts begin to differ.
func apart(a, b string) string {
	at := 0
	for at < len(a) && at < len(b) && a[at] == b[at] {
		at++
	}
	from := max(0, at-60)
	return fmt.Sprintf("%q against %q", short(a[from:], 160), short(b[from:], 160))
}

func lastOf(text string) string { return fmt.Sprintf("%q", text[max(0, len(text)-60):]) }

func (m *matcher) token(kind tokenKind, a, b string) string {
	switch kind {
	case cursorToken:
		return m.cursor(strings.Trim(a[len(cursorField):], `"`), strings.Trim(b[len(cursorField):], `"`))
	case timeToken:
		return m.times(a, b)
	default:
		return m.ids(a, b)
	}
}

// ids makes two IDs twins, or checks that they are. Two IDs of another kind are none: the
// version of a UUID stands in it.
func (m *matcher) ids(a, b string) string {
	if a == b && !isUUID(a) {
		return ""
	}
	if versionOf(a) != versionOf(b) {
		return fmt.Sprintf("the IDs %q and %q are of two kinds", a, b)
	}
	twin, known := m.twins[judge][a]
	other, taken := m.twins[candidate][b]
	switch {
	case !known && !taken:
		m.twins[judge][a], m.twins[candidate][b] = b, a
		return ""
	case known && twin == b:
		return ""
	default:
		return fmt.Sprintf("the ID %q of the reference was %q before, and is %q; that one was %q", a, twin, b, other)
	}
}

// versionOf returns the version of a UUID, or 0 for another ID.
func versionOf(id string) byte {
	if !isUUID(id) {
		return 0
	}
	return id[14]
}

// times compares two times as they are written. Zone and precision have to be the same. A
// time that a server read from its clock during a step has to be from the same step.
func (m *matcher) times(a, b string) string {
	atA, errA := time.Parse(time.RFC3339Nano, a)
	atB, errB := time.Parse(time.RFC3339Nano, b)
	if errA != nil || errB != nil || zoneOf(a) != zoneOf(b) {
		return fmt.Sprintf("the times %s and %s are not written alike", a, b)
	}
	if strings.Contains(a, ".") != strings.Contains(b, ".") {
		return fmt.Sprintf("only one of the times %s and %s has a fraction", a, b)
	}
	return m.instants(atA, atB)
}

// zoneOf returns the end of a time: Z or the distance to it.
func zoneOf(text string) string {
	if strings.HasSuffix(text, "Z") {
		return "Z"
	}
	return text[len(text)-len("+00:00"):]
}

func (m *matcher) instants(a, b time.Time) string {
	opA, inA := m.step(judge, a)
	opB, inB := m.step(candidate, b)
	// A time in milliseconds can lie before the step that it is from.
	coarse := a.Nanosecond()%int(time.Millisecond) == 0 || b.Nanosecond()%int(time.Millisecond) == 0
	if inA && inB && opA == opB {
		return ""
	}
	if (inA || inB) && !coarse && m.slack == 0 {
		return fmt.Sprintf("the time %s is from %s, and %s from %s", a.Format(time.RFC3339Nano), stepName(opA, inA), b.Format(time.RFC3339Nano), stepName(opB, inB))
	}
	return m.seconds(a.Unix(), b.Unix())
}

func stepName(op int, known bool) string {
	if !known {
		return "no step"
	}
	return fmt.Sprintf("step %d", op)
}

// seconds compares two times in whole seconds. A step runs within one second on both
// servers, or the run does not count. So what they compute from it in whole seconds is the
// same, and there is no tolerance except for what happens by itself.
func (m *matcher) seconds(a, b int64) string {
	if apart := time.Duration(max(a-b, b-a)) * time.Second; apart > m.slack {
		return fmt.Sprintf("the times %s and %s are %s apart", time.Unix(a, 0).UTC().Format(time.RFC3339), time.Unix(b, 0).UTC().Format(time.RFC3339), apart)
	}
	return ""
}

// step returns the step during which a server saw this time on its clock.
func (m *matcher) step(s side, at time.Time) (int, bool) {
	for i := len(m.windows[s]) - 1; i >= 0; i-- {
		if w := &m.windows[s][i]; !at.Before(w.begin) && !at.After(w.end) {
			return w.op, true
		}
	}
	return 0, false
}

// cursor compares two cursors by what is in them: most of them are the key on which a page
// ended.
func (m *matcher) cursor(a, b string) string {
	rawA, errA := base64.RawURLEncoding.DecodeString(a)
	rawB, errB := base64.RawURLEncoding.DecodeString(b)
	if errA != nil || errB != nil {
		return fmt.Sprintf("the cursors %q and %q", a, b)
	}
	keyA, keyB := string(rawA), string(rawB)
	insideA, shard := readCursor(keyA)
	insideB, _ := readCursor(keyB) // another shard is another kind of key
	m.shard = shard
	if why := m.keys(insideA, insideB); why != "" {
		return "the cursors differ: " + why
	}
	return ""
}

// order checks the sequence numbers. They can have gaps, and two servers can have
// different ones, but they have to sort the tasks in the same way.
func (m *matcher) order() string {
	for _, shard := range slices.Sorted(maps.Keys(m.sequences)) {
		pairs := m.sequences[shard]
		for i, one := range pairs {
			for _, other := range pairs[:i] {
				if (one[0] < other[0]) != (one[1] < other[1]) || (one[0] == other[0]) != (one[1] == other[1]) {
					return fmt.Sprintf("the reference has the sequences %d and %d in shard %s where the other server has %d and %d", other[0], one[0], shard, other[1], one[1])
				}
			}
		}
	}
	return ""
}
