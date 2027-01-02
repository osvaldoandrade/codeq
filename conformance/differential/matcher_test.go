package differential

import (
	"encoding/base64"
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

const (
	idA     = "01a2d5e9-ef5b-713c-9b47-e63683d35e2d"
	idB     = "01a2d5e9-ef5b-718a-b612-835670c9a8e6"
	idC     = "01a2d5e9-f15d-7756-9ece-7f6bb3158b7c"
	random  = "7f6bb315-8b7c-4756-9ece-01a2d5e9f15d"
	hashed  = "7f6bb315-8b7c-5756-9ece-01a2d5e9f15d"
	instant = "2026-12-25T10:00:21"
)

// matching returns a matcher for which step 1 took the whole second of instant, and step 2
// the one after it.
func matching(t *testing.T, slack time.Duration) *matcher {
	t.Helper()
	begin, err := time.Parse(time.RFC3339, instant+"Z")
	if err != nil {
		t.Fatal(err)
	}
	m := newMatcher(slack)
	for op := range 2 {
		from := begin.Add(time.Duration(op) * time.Second)
		for _, s := range sides {
			m.during(op+1, s, &answer{begin: from, end: from.Add(time.Second - time.Nanosecond)})
		}
	}
	return m
}

func TestTextHasToBeTheSame(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, a, b string
		slack      time.Duration
		differ     bool
	}{
		{name: "the same", a: `{"a":1}`, b: `{"a":1}`},
		{name: "the order of fields", a: `{"a":1,"b":2}`, b: `{"b":2,"a":1}`, differ: true},
		{name: "a space", a: `{"a":1}`, b: `{"a": 1}`, differ: true},
		{name: "an escape", a: `"<"`, b: `"\u003c"`, differ: true},
		{name: "the form of a number", a: `1.0`, b: `1`, differ: true},
		{name: "a field left out", a: `{"id":"` + idA + `","b":2}`, b: `{"id":"` + idB + `"}`, differ: true},
		{name: "two IDs", a: `"` + idA + `"`, b: `"` + idB + `"`},
		{name: "IDs of two kinds", a: random, b: hashed, differ: true},
		{name: "an ID and a text", a: idA, b: "run1.job-1", differ: true},
		{name: "one ID for two things", a: idA + " " + idC, b: idB + " " + idB, differ: true},
		{name: "two IDs for one thing", a: idA + " " + idA, b: idB + " " + idC, differ: true},
		{name: "an ID again", a: idA + " " + idC + " " + idA, b: idB + " " + random[:14] + "7" + random[15:] + " " + idB},
		{name: "two request IDs", a: strings.Repeat("a", 32), b: strings.Repeat("b", 32)},
		{name: "a longer request ID", a: strings.Repeat("a", 32), b: strings.Repeat("b", 33), differ: true},
		{name: "times of one step", a: instant + ".25Z", b: instant + ".75Z"},
		{name: "times of two steps", a: instant + ".25Z", b: "2026-12-25T10:00:22.25Z", differ: true},
		{name: "a time of a step and another", a: instant + ".25Z", b: "2026-12-25T10:00:20.25Z", differ: true},
		{name: "whole seconds", a: "2026-12-25T11:00:00Z", b: "2026-12-25T11:00:01Z", differ: true},
		{name: "whole seconds with slack", a: "2026-12-25T11:00:00Z", b: "2026-12-25T11:00:01Z", slack: time.Second},
		{name: "more than the slack", a: "2026-12-25T11:00:00Z", b: "2026-12-25T11:00:02Z", slack: time.Second, differ: true},
		{name: "another zone", a: instant + ".25Z", b: "2026-12-25T07:00:21.25-03:00", differ: true},
		{name: "a fraction on one side", a: instant + ".25Z", b: instant + "Z", differ: true},
		{name: "no time", a: instant + "Z", b: `null`, differ: true},
		{name: "two events", a: "evt-0123456789abcdef-" + idA, b: "evt-fedcba9876543210-" + idB},
		{name: "two hashes of another length", a: "0123456789abcdef", b: "fedcba9876543210", differ: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if why := matching(t, test.slack).text(test.a, test.b); (why != "") != test.differ {
				t.Errorf("%s and %s: %q", test.a, test.b, why)
			}
		})
	}
}

func number8(n uint64) string { return string(binary.BigEndian.AppendUint64(nil, n)) }

func TestCursorIsComparedByWhatIsInIt(t *testing.T) {
	t.Parallel()
	page := func(key string) string {
		return `{"tasks":[],"nextCursor":"` + base64.RawURLEncoding.EncodeToString([]byte(key)) + `"}`
	}
	entry := func(command string, sequence uint64, id string) string {
		return "codeq/q/" + command + "/a/pending/\x05/" + number8(sequence) + "/" + id
	}
	for _, test := range []struct {
		name, a, b string
		differ     bool
	}{
		{name: "the twin of an entry", a: page(entry("render", 4, idA)), b: page(entry("render", 9, idB))},
		{name: "another queue", a: page(entry("render", 4, idA)), b: page(entry("orders", 4, idA)), differ: true},
		{name: "no cursor", a: page(entry("render", 4, idA)), b: `{"tasks":[]}`, differ: true},
		{name: "another kind of key", a: page(entry("render", 4, idA)), b: page("codeq/q/render/a/dlq/" + idA), differ: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if why := matching(t, 0).text(test.a, test.b); (why != "") != test.differ {
				t.Errorf("%q", why)
			}
		})
	}
}

func TestSequencesHaveToSortTheTasksAlike(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		pairs  [][2]uint64
		others [][2]uint64
		differ bool
	}{
		{name: "gaps", pairs: [][2]uint64{{1, 10}, {2, 25}, {7, 26}}},
		{name: "another order", pairs: [][2]uint64{{1, 10}, {2, 9}}, differ: true},
		{name: "one number twice", pairs: [][2]uint64{{1, 10}, {2, 10}}, differ: true},
		{name: "the same pair twice", pairs: [][2]uint64{{1, 10}, {1, 10}}},
		{name: "another order than in another shard", pairs: [][2]uint64{{1, 10}}, others: [][2]uint64{{2, 9}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			m := matching(t, 0)
			m.sequences = map[string][][2]uint64{firstShard: test.pairs, "1": test.others}
			if why := m.order(); (why != "") != test.differ {
				t.Errorf("%q", why)
			}
		})
	}
}

func TestAnswers(t *testing.T) {
	t.Parallel()
	with := func(status int, header, body string) *answer {
		a := &answer{status: status, header: map[string][]string{}, body: []byte(body)}
		if name, value, has := strings.Cut(header, ": "); has {
			a.header.Set(name, value)
		}
		return a
	}
	const refused = `{"error":"invalid_request","message":"invalid body: `
	for _, test := range []struct {
		name  string
		a, b  *answer
		class string
	}{
		{"the same", with(200, "", "{}"), with(200, "", "{}"), ""},
		{"the status", with(200, "", "{}"), with(202, "", "{}"), "status 200 and 202"},
		{"a header", with(200, "Retry-After: 5", "{}"), with(200, "", "{}"), "headers"},
		{"the clock", with(200, "Date: Fri, 25 Dec 2026 10:00:21 GMT", "{}"), with(200, "", "{}"), ""},
		{"the words of a JSON library", with(400, "", refused+`unexpected EOF"}`), with(400, "", refused+`EOF while parsing"}`), ""},
		{"another reason", with(400, "", refused+`unexpected EOF"}`), with(400, "", `{"error":"invalid_request","message":"too long"}`), inBody},
		{"another code", with(400, "", refused+`x"}`), with(400, "", `{"error":"bad","message":"invalid body: x"}`), inBody},
		{"no answer", with(200, "", "{}"), &answer{failure: errTooLong}, "no answer at all"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			class := ""
			if found := matching(t, 0).answers(test.a, test.b); found != nil {
				class = found.class
			}
			if class != test.class {
				t.Errorf("the class is %q, want %q", class, test.class)
			}
		})
	}
}

// Two servers whose clocks show the same microsecond give a copy the same ID.
func TestAnIDThatBothServersHaveIsItsOwnTwin(t *testing.T) {
	t.Parallel()
	for name, learn := range map[string]func(m *matcher) string{
		"in the same answer":  func(m *matcher) string { return m.text(`{"id":"`+hashed+`"}`, `{"id":"`+hashed+`"}`) },
		"in different ones":   func(m *matcher) string { return m.text(`["`+hashed+`","`+idA+`"]`, `["`+hashed+`","`+idB+`"]`) },
		"of two stored tasks": func(m *matcher) string { return m.ids(hashed, hashed) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := matching(t, 0)
			if why := learn(m); why != "" {
				t.Fatal(why)
			}
			if got := m.canonical(candidate, hashed); got != hashed {
				t.Errorf("the ID stands for %q", got)
			}
			if why := m.text(strings.Replace(hashed, "7f", "8f", 1), hashed); why == "" {
				t.Error("the ID has two twins")
			}
		})
	}
}
