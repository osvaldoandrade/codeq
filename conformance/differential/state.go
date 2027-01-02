package differential

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// states compares what a run has left in both stores, and says what is different. First it
// finds out which entries belong together, and then it compares them as strictly as the
// answers.
func (m *matcher) states(stores [2][]*entry) []*difference {
	m.introduce(stores)
	var groups [2]map[string][]*entry
	for _, s := range sides {
		groups[s] = map[string][]*entry{}
		for _, e := range stores[s] {
			name := m.place(s, e)
			groups[s][name] = append(groups[s][name], e)
		}
	}
	var found []*difference
	for _, name := range slices.Sorted(maps.Keys(groups[judge])) {
		found = append(found, m.group(groups[judge][name], groups[candidate][name])...)
		delete(groups[candidate], name)
	}
	for _, name := range slices.Sorted(maps.Keys(groups[candidate])) {
		found = append(found, m.group(nil, groups[candidate][name])...)
	}
	if why := m.order(); why != "" {
		found = append(found, &difference{"sequences", why})
	}
	return found
}

// group compares the entries that have the same place. There is more than one where only
// the time or the sequence tells them apart, as with the records of the audit trail.
func (m *matcher) group(a, b []*entry) []*difference {
	slices.SortStableFunc(a, earlier)
	slices.SortStableFunc(b, earlier)
	var found []*difference
	for i := range max(len(a), len(b)) {
		switch {
		case i >= len(b):
			found = append(found, &difference{"only the reference changed " + a[i].key.kind, a[i].String()})
		case i >= len(a):
			found = append(found, &difference{"only the server under test changed " + b[i].key.kind, b[i].String()})
		default:
			if what, why := m.entry(a[i], b[i]); why != "" {
				found = append(found, &difference{what + " of " + a[i].key.kind, fmt.Sprintf("%s\n  reference:  %v\n  under test: %v", why, a[i], b[i])})
			}
		}
	}
	return found
}

// entry compares two entries, and returns which part of them differs and why.
func (m *matcher) entry(a, b *entry) (what, why string) {
	m.shard = strconv.Itoa(a.shard)
	if why := m.keys(a.key, b.key); why != "" {
		return "key", why
	}
	if a.gone != b.gone {
		return "deletion", "only one of the servers has deleted the entry"
	}
	if noteA, noteB := readNote(a), readNote(b); noteA != nil && noteB != nil {
		return "note", m.keys(noteA, noteB)
	}
	if a.value == b.value {
		return "", ""
	}
	return "value", m.text(sorted(a.value), sorted(b.value))
}

// readNote reads the value of the entry of a task that has a concurrency key: a version,
// flags, the limit and the sequence of the task, and the key (entry_note.go). It is nil for
// any other value.
func readNote(e *entry) *key {
	if e.key.kind != "q" || len(e.value) < 4 || e.value[0] != 1 {
		return nil
	}
	rest := []byte(e.value[2:])
	limit, read := binary.Uvarint(rest)
	if read <= 0 {
		return nil
	}
	sequence, more := binary.Uvarint(rest[read:])
	if more <= 0 {
		return nil
	}
	return &key{kind: "note", parts: []part{
		{name: "flags", text: strconv.Itoa(int(e.value[1]))},
		{name: "limit", text: strconv.FormatUint(limit, 10)},
		{name: "sequence", is: isSequence, number: sequence},
		{name: concurrencyField, text: string(rest[read+more:])},
	}}
}

// place names where an entry belongs: its key without the times and the sequences, which
// are compared later, with its shard, and with the IDs of the reference in place of those of
// the other server.
func (m *matcher) place(s side, e *entry) string {
	name := []string{e.key.kind, strconv.Itoa(e.shard)}
	for i := range e.key.parts {
		if p := &e.key.parts[i]; p.is == isText || p.is == isID {
			name = append(name, m.canonical(s, p.text))
		}
	}
	return strings.Join(name, "\x00")
}

// canonical puts the twins of the reference into a text. An ID without a twin and a time are
// left open.
func (m *matcher) canonical(s side, text string) string {
	var out strings.Builder
	end := 0
	for _, own := range tokens(text) {
		out.WriteString(text[end:own.start])
		twin, known := m.twins[s][text[own.start:own.end]]
		switch {
		case !known:
			out.WriteByte('?')
		case s == judge:
			out.WriteString(text[own.start:own.end])
		default:
			out.WriteString(twin)
		}
		end = own.end
	}
	return out.String() + text[end:]
}

// earlier sorts entries by the numbers in their keys, and then by the times in them: the
// key of a slot of a schedule has its time in a text.
func earlier(a, b *entry) int {
	for i := range min(len(a.key.parts), len(b.key.parts)) {
		if order := cmp.Compare(a.key.parts[i].number, b.key.parts[i].number); order != 0 {
			return order
		}
	}
	return slices.CompareFunc(timesIn(a.key), timesIn(b.key), time.Time.Compare)
}

func timesIn(k *key) []time.Time {
	var all []time.Time
	for i := range k.parts {
		for _, own := range tokens(k.parts[i].text) {
			if own.kind != timeToken {
				continue
			}
			if at, err := time.Parse(time.RFC3339Nano, k.parts[i].text[own.start:own.end]); err == nil {
				all = append(all, at)
			}
		}
	}
	return all
}

// introduce finds the twins of the tasks that no answer has named. Most of them are the
// copies that a dead-letter topic gets. A task is known by what it is and where it came
// from, and among equals by when it was created.
func (m *matcher) introduce(stores [2][]*entry) {
	var strangers [2][]*unknownTask
	for _, s := range sides {
		for _, e := range stores[s] {
			if e.key.kind != tasksField || e.gone || !isUUID(e.key.parts[0].text) {
				continue
			}
			if _, known := m.twins[s][e.key.parts[0].text]; !known {
				strangers[s] = append(strangers[s], m.describe(s, e))
			}
		}
		slices.SortFunc(strangers[s], func(a, b *unknownTask) int {
			return cmp.Or(strings.Compare(a.looks, b.looks), a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.id, b.id))
		})
	}
	for i := range min(len(strangers[judge]), len(strangers[candidate])) {
		a, b := strangers[judge][i], strangers[candidate][i]
		if a.looks == b.looks {
			m.ids(a.id, b.id)
		}
	}
}

type unknownTask struct {
	id, looks  string
	Command    string
	Payload    string
	CreatedAt  time.Time
	DeadLetter struct{ TaskID string }
}

func (m *matcher) describe(s side, e *entry) *unknownTask {
	t := &unknownTask{id: e.key.parts[0].text}
	// A value that is no task is different from the one of the other server, and the
	// comparison of the two says so.
	_ = json.Unmarshal([]byte(e.value), t)
	t.looks = strings.Join([]string{t.Command, m.canonical(s, t.DeadLetter.TaskID), t.Payload}, "\x00")
	return t
}
