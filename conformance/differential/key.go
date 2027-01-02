package differential

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The keys of a store are in internal/storage/adapter/pebble/keys.go and the files that it
// names. They are read here once more, on purpose: a mistake in the code that writes the
// keys is not repeated by the code that reads them back.

// key is a key of the store, taken apart.
type key struct {
	kind  string
	parts []part
}

// part is a part of a key. A name is text or an ID. Everything else is a number.
type part struct {
	name   string
	is     partKind
	text   string
	number uint64
}

type partKind int

const (
	isText partKind = iota
	isID
	isSeconds
	isMillis
	isNanos
	isSequence
)

func (p *part) String() string {
	switch p.is {
	case isText, isID:
		return fmt.Sprintf("%s=%q", p.name, p.text)
	case isSequence:
		return fmt.Sprintf("%s=%d", p.name, p.number)
	default:
		return p.name + "=" + p.time().UTC().Format(time.RFC3339Nano)
	}
}

func (p *part) time() time.Time {
	n := int64(p.number & (1<<63 - 1)) // #nosec G115 -- the highest bit is gone.
	switch p.is {
	case isSeconds:
		return time.Unix(n, 0)
	case isMillis:
		return time.UnixMilli(n)
	default:
		return time.Unix(0, n)
	}
}

func (k *key) String() string {
	line := append(make([]string, 0, 1+len(k.parts)), k.kind)
	for i := range k.parts {
		line = append(line, k.parts[i].String())
	}
	return strings.Join(line, " ")
}

// keyReader takes a key apart from its start. What does not fit becomes text, so a key that
// nobody knows is compared byte for byte.
type keyReader struct {
	rest string
	key  *key
	bad  bool
}

// until reads a part that ends with a slash.
func (r *keyReader) until(name string, is partKind) string {
	text, rest, found := strings.Cut(r.rest, "/")
	r.bad = r.bad || !found
	r.rest = rest
	r.key.parts = append(r.key.parts, part{name: name, is: is, text: text})
	return text
}

// end reads the last part.
func (r *keyReader) end(name string, is partKind) {
	r.key.parts = append(r.key.parts, part{name: name, is: is, text: r.rest})
	r.rest = ""
}

// number reads eight bytes and the slash behind them.
func (r *keyReader) number(name string, is partKind) {
	if r.bad || len(r.rest) < 9 || r.rest[8] != '/' {
		r.bad = true
		return
	}
	r.key.parts = append(r.key.parts, part{name: name, is: is, number: binary.BigEndian.Uint64([]byte(r.rest[:8]))})
	r.rest = r.rest[9:]
}

// layouts read the keys behind "codeq/", by what they start with. A longer start comes
// before a shorter one.
var layouts = []struct {
	start string
	read  func(r *keyReader)
}{
	{"tasks/", func(r *keyReader) { r.end("task", isID) }},
	{"results/", func(r *keyReader) { r.end("task", isID) }},
	{"idempo/", func(r *keyReader) { r.end("key", isText) }},
	{"dedupe/", func(r *keyReader) { r.end("key", isText) }},
	{"ttl/", func(r *keyReader) { r.number("until", isSeconds); r.end("task", isID) }},
	{"q/", readQueueKey},
	{"outbox/body/", func(r *keyReader) { r.end("event", isID) }},
	{"outbox/content/", func(r *keyReader) { r.number("until", isMillis); r.end("event", isID) }},
	{"outbox/due/", func(r *keyReader) {
		r.until("tenant", isText)
		r.until("destination", isText)
		r.number("due", isMillis)
		r.number("occurred", isMillis)
		r.end("event", isID)
	}},
	{"outbox/failed/", func(r *keyReader) { r.until("tenant", isText); r.until("task", isID); r.end("event", isID) }},
	{"admin/audit/", func(r *keyReader) { r.until("tenant", isText); r.number("at", isNanos); r.end("record", isID) }},
	{"admin/", func(r *keyReader) { r.until("catalog", isText); r.end("name", isText) }},
	{"absolute/", func(r *keyReader) { r.end("task", isID) }},
	{references, func(r *keyReader) { r.until("task", isID) }}, // and then another key, see readKey
	{"absolute-topics/", func(r *keyReader) { r.until("topic", isText); r.end("task", isID) }},
}

// readQueueKey reads the entry of a task in the index of its queue. Neither a command nor a
// tenant has a slash in it.
func readQueueKey(r *keyReader) {
	r.until("command", isText)
	r.until("tenant", isText)
	switch r.until("state", isText) {
	case "pending":
		if len(r.rest) < 2 || r.rest[1] != '/' {
			r.bad = true
			return
		}
		r.key.parts = append(r.key.parts, part{name: "priority", is: isText, text: strconv.Itoa(int(r.rest[0]))})
		r.rest = r.rest[2:]
		r.number("sequence", isSequence)
	case delayed, "done":
		r.number("at", isSeconds)
	}
	r.end("task", isID)
}

// references starts a key that has another key in it.
const references = "absolute-refs/"

// unknownKey is a key that is compared as it is.
func unknownKey(raw string) *key {
	return &key{kind: "other", parts: []part{{name: "key", text: raw}}}
}

func readKey(raw string) *key {
	name, own := strings.CutPrefix(raw, "codeq/")
	for _, layout := range layouts {
		rest, fits := strings.CutPrefix(name, layout.start)
		if !own || !fits {
			continue
		}
		r := &keyReader{rest: rest, key: &key{kind: strings.TrimSuffix(layout.start, "/")}}
		layout.read(r)
		if layout.start == references {
			inner, err := base64.RawURLEncoding.DecodeString(r.rest)
			r.bad = r.bad || err != nil
			nested := readKey(string(inner))
			r.key.kind += " to " + nested.kind
			r.key.parts = append(r.key.parts, nested.parts...)
		}
		if !r.bad {
			return r.key
		}
	}
	return unknownKey(raw)
}

// firstShard is the name of the first shard, and of the only one.
const firstShard = "0"

// readCursor reads what is in a cursor: a key of the store, the place of an audit record,
// or a shard and a cursor in it. It returns the name of that shard as well.
func readCursor(raw string) (k *key, shard string) {
	if strings.HasPrefix(raw, "codeq/") {
		return readKey(raw), firstShard
	}
	if len(raw) > 9 && raw[8] == '/' && isUUID(raw[9:]) {
		r := &keyReader{rest: raw, key: &key{kind: "audit position"}}
		r.number("at", isNanos)
		r.end("record", isID)
		return r.key, firstShard
	}
	var inShard struct{ P, C string }
	if json.Unmarshal([]byte(raw), &inShard) == nil && inShard.P != "" {
		inner, err := base64.RawURLEncoding.DecodeString(inShard.C)
		if err == nil {
			k, _ := readCursor(string(inner))
			k.kind += " in shard " + inShard.P
			return k, inShard.P
		}
	}
	return unknownKey(raw), firstShard
}

// keys compares two keys part by part.
func (m *matcher) keys(a, b *key) string {
	if a.kind != b.kind || len(a.parts) != len(b.parts) {
		return fmt.Sprintf("%v against %v", a, b)
	}
	for i := range a.parts {
		if why := m.part(&a.parts[i], &b.parts[i]); why != "" {
			return why
		}
	}
	return ""
}

func (m *matcher) part(a, b *part) string {
	if a.name != b.name || a.is != b.is {
		return fmt.Sprintf("%v against %v", a, b)
	}
	switch a.is {
	case isText, isID:
		if why := m.text(a.text, b.text); why != "" {
			return a.name + ": " + why
		}
	case isSequence:
		m.sequences[m.shard] = append(m.sequences[m.shard], [2]uint64{a.number, b.number})
	default:
		if why := m.instants(a.time(), b.time()); why != "" {
			return a.name + ": " + why
		}
	}
	return ""
}
