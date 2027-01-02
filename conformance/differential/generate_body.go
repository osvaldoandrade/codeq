package differential

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// field is a field of a JSON object. Its value is JSON. An object can have the same field
// twice, and keeps the order.
type field struct{ name, value string }

type fields []field

// What stands in many bodies.
const (
	null        = "null"
	plain       = `{"a":1}`
	yes         = "true"
	tiers       = "priorityTiers"
	attempts    = "maxAttempts"
	taskIDField = "taskId"

	commandField       = "command"
	payloadField       = "payload"
	idempotencyField   = "idempotencyKey"
	deduplicationField = "deduplicationKey"
	concurrencyField   = "concurrencyKey"
	statusField        = "status"
	// tasksField is also what the store calls them.
	tasksField = "tasks"
)

func (f fields) String() string {
	var text strings.Builder
	text.WriteByte('{')
	for i := range f {
		if i > 0 {
			text.WriteByte(',')
		}
		text.WriteString(quoted(f[i].name) + ":" + f[i].value)
	}
	text.WriteByte('}')
	return text.String()
}

// beyond stands in a list of values in front of those that a server may refuse.
const beyond = "|"

// some adds a field in so many cases of a hundred.
func (g *generator) some(f *fields, percent int, name string, values ...string) {
	if g.chance(percent) {
		*f = append(*f, field{name, g.value(values...)})
	}
}

// value returns one of the values. Only a wild step gets one from beyond.
func (g *generator) value(values ...string) string {
	end := slices.Index(values, beyond)
	if end < 0 {
		return one(g, values...)
	}
	if at := g.rng.IntN(len(values) - 1); g.wild && at >= end {
		return values[at+1]
	}
	return one(g, values[:end]...)
}

// quoted writes a text in JSON. The references in it stay readable.
func quoted(text string) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(text); err != nil {
		return `""` // a string always has a JSON form
	}
	return strings.TrimSpace(out.String())
}

func list(items []string) string { return "[" + strings.Join(items, ",") + "]" }

// around returns values for a whole number with a limit: the limit, one more, and others.
func around(limit int, values ...string) []string {
	all := append(make([]string, 0, len(values)+3), strconv.Itoa(limit))
	if !slices.Contains(values, beyond) {
		values = append(values, beyond)
	}
	return append(append(all, values...), strconv.Itoa(limit+1))
}

// odd writes a body in a way that a client should not.
func (g *generator) odd(body fields) string {
	text := body.String()
	switch g.rng.IntN(9) {
	case 0:
		return text[:g.rng.IntN(len(text))]
	case 1:
		return text + one(g, " \n", "}", "{}", " x", ",", "\x00")
	case 2:
		return one(g, " ", "{{hex:efbbbf}}", "//\n") + text
	case 3:
		return one(g, "", null, "[]", `"text"`, "{}", "0", "{{hex:ff}}", `{"a"}`, "{'a':1}", "{\"a\":1,}", "[{}]")
	case 4:
		return append(slices.Clone(body), field{"surprise", one(g, "1", null, `{"a":[1]}`)}).String()
	}
	if len(body) == 0 {
		return " {} "
	}
	return unhurried(g.oddField(slices.Clone(body))).String()
}

// unhurried takes the short times out of a body. A claim that waits for a second or two takes
// more than the second that a step has, and a lease or a delay that ends within minutes would
// end in the middle of a later sequence, not at the same moment on both servers.
func unhurried(body fields) fields {
	const suffix = "seconds"
	for i := range body {
		name := body[i].name
		if n, err := strconv.Atoi(body[i].value); err != nil || n < 1 || n > 100 {
			continue
		}
		switch {
		case strings.EqualFold(name, "waitSeconds"):
			body[i].value = "0"
		case strings.HasSuffix(strings.ToLower(strings.ReplaceAll(name, "\u017f", "s")), suffix):
			body[i].value = "600"
		}
	}
	return body
}

// oddField changes a field of a body, which is not empty.
func (g *generator) oddField(body fields) fields {
	changed := &body[g.rng.IntN(len(body))]
	switch g.rng.IntN(4) {
	case 0: // another type, or a number that is hard to hold
		changed.value = one(g, `"text"`, "1", "true", null, "[]", "{}", "1.5", "1e2", "1.0", "-1", "-0",
			"9007199254740993", "9223372036854775808", "1e400", `""`, `["a",1]`, plain)
	case 1: // the case of a name. encoding/json takes these for the same one
		changed.name = one(g, strings.ToUpper(changed.name), strings.ToLower(changed.name),
			strings.Replace(changed.name, "s", "\u017f", 1), strings.Replace(changed.name, "k", "\u212a", 1))
	case 2: // the same name twice
		body = append(body, field{one(g, changed.name, strings.ToUpper(changed.name)), one(g, body[0].value, null, "2", `"twice"`, `{"b":2}`)})
	default: // texts that are hard to write
		changed.value = one(g, `"{{hex:ff}}"`, `"a{{hex:c3}}b"`, `"\ud800"`, `"\ud83d\ude00"`, `"\u0000"`, `"\u2028<b>&amp;"`, "\"a\tb\"", `"\x41"`,
			"{{repeat:10001:[}}{{repeat:10001:]}}", "{{repeat:9990:[}}{{repeat:9990:]}}", "{{repeat:4000:[}}{{repeat:4000:]}}", `{"a":{{repeat:200:[}}1{{repeat:200:]}}}`)
	}
	return body
}
