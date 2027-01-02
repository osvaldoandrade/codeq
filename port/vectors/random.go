package main

import (
	"math/rand/v2"
	"strconv"
	"strings"
)

// drawn is a source of inputs that are the same each time.
type drawn struct{ *rand.Rand }

func seeded(seed uint64) drawn { return drawn{rand.New(rand.NewPCG(seed, 0))} } // #nosec G404 -- no secret is drawn.

// pick returns one of the choices.
func pick[T any](d drawn, choices ...T) T { return choices[d.IntN(len(choices))] }

// some returns n results of draw.
func some[T any](n int, draw func() T) []T {
	out := make([]T, n)
	for i := range out {
		out[i] = draw()
	}
	return out
}

// name returns letters, digits and what else a name of some kind may have.
func (d drawn) name(alphabet string, longest int) string {
	out := make([]byte, 1+d.IntN(longest))
	for i := range out {
		out[i] = alphabet[d.IntN(len(alphabet))]
	}
	return string(out)
}

// spaces returns what JSON has between its tokens.
func (d drawn) spaces() string { return pick(d, "", "", "", " ", "\n", "\t", "\r\n ") }

// json returns a JSON value that is nested at most depth times.
func (d drawn) json(depth int) string {
	kinds := 7
	if depth == 0 {
		kinds = 5
	}
	switch d.IntN(kinds) {
	case 0:
		return pick(d, "true", "false", "null")
	case 1, 2:
		return d.jsonNumber()
	case 3, 4:
		return d.jsonString()
	case 5:
		items := some(d.IntN(4), func() string { return d.spaces() + d.json(depth-1) + d.spaces() })
		return "[" + strings.Join(items, ",") + d.spaces() + "]"
	default:
		members := some(d.IntN(5), func() string {
			return d.spaces() + d.jsonString() + d.spaces() + ":" + d.spaces() + d.json(depth-1) + d.spaces()
		})
		return "{" + strings.Join(members, ",") + d.spaces() + "}"
	}
}

func (d drawn) jsonNumber() string {
	out := pick(d, "", "-") + pick(d, "0", strconv.Itoa(1+d.IntN(99)), strconv.FormatUint(d.Uint64()|1, 10))
	if d.IntN(3) == 0 {
		out += "." + strconv.Itoa(d.IntN(1000))
	}
	if d.IntN(4) == 0 {
		out += pick(d, "e", "E") + pick(d, "", "+", "-") + strconv.Itoa(d.IntN(400))
	}
	return out
}

// jsonPieces are what strings are made of: letters, what has an escape, and what
// the writers treat in a way of their own.
var jsonPieces = []string{
	"a", "b", "key", "Z", "0", " ", "/", `\/`, `\"`, `\\`, `\b`, `\f`, `\n`, `\r`, `\t`, `\u0000`, `\u001f`,
	"<", ">", "&", `\u003c`, "'", "\u007f", "\u0080", "é", `\u00e9`, `\u00E9`, "ß", "İ", "ς", "\u2028", "\u2029",
	`\u2028`, "\ufeff", "\ufffd", "日本", "😀", `\ud83d\ude00`, `\ud83d`, `\ude00`, `\ud83d\u0041`, `\ud83d\ud83d\ude00`,
}

func (d drawn) jsonString() string {
	return `"` + strings.Join(some(d.IntN(5), func() string { return pick(d, jsonPieces...) }), "") + `"`
}
