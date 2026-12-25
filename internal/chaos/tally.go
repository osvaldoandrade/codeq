package chaos

import (
	"fmt"
	"sort"
	"strings"
)

// Tally counts the operations of a history, for the summary a scenario logs.
type Tally struct {
	// Counts holds the operations of each kind by outcome.
	Counts map[Kind]map[Outcome]int
	// Unknown holds the operations whose outcome is unknown, by kind, HTTP
	// status and error, so that an answer the server should not give (a 400
	// for a write it could not replicate, say) stands out.
	Unknown map[string]int
	// Faults is the number of faults the nemesis injected.
	Faults int
}

// Summarize tallies a history.
func Summarize(ops []Op) Tally {
	t := Tally{Counts: map[Kind]map[Outcome]int{}, Unknown: map[string]int{}}
	for i := range ops {
		op := &ops[i]
		if op.Kind == KindFault {
			t.Faults++
			continue
		}
		if t.Counts[op.Kind] == nil {
			t.Counts[op.Kind] = map[Outcome]int{}
		}
		t.Counts[op.Kind][op.Outcome]++
		if op.Outcome == Unknown {
			t.Unknown[fmt.Sprintf("%s %d %s", op.Kind, op.Status, op.Error)]++
		}
	}
	return t
}

// String renders the counts on one line per kind and the unknown outcomes
// on one line each, most frequent first.
func (t Tally) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "faults injected: %d\n", t.Faults)
	for _, kind := range []Kind{KindCreate, KindClaim, KindResult, KindNack, KindAbandon, KindSchedule} {
		c := t.Counts[kind]
		if len(c) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%-8s ack %d, rejected %d, unknown %d\n", kind, c[Ack], c[Rejected], c[Unknown])
	}
	keys := sortedKeys(t.Unknown)
	sort.SliceStable(keys, func(i, j int) bool { return t.Unknown[keys[i]] > t.Unknown[keys[j]] })
	for _, k := range keys {
		fmt.Fprintf(&b, "  unknown: %4d x %s\n", t.Unknown[k], k)
	}
	return b.String()
}
