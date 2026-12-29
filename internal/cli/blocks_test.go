package cli

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// block is a command in one of the files in testdata, with what it did, or a comment. The
// head of each file says how a block is written.
type block struct {
	comment string // with everything up to the command
	command string
	// stdin are the lines of the standard input. typed says that somebody types them at a
	// terminal.
	stdin string
	typed bool
	// until is a text of the output after which the command is interrupted.
	until string
	// answers are those of the server, one after the other.
	answers []string

	// requests are what the command sent.
	requests []string
	ended
}

func readBlocks(t *testing.T, path string) []block {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blocks := []block{{}}
	last := &blocks[0]
	for line := range strings.Lines(string(text)) {
		kind, _, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		if last.command != "" && (kind == "" || kind == "#" || kind == "$") {
			blocks = append(blocks, block{})
			last = &blocks[len(blocks)-1]
		}
		if err := last.add(line); err != nil {
			t.Fatalf("%s has the line %q: %v", path, line, err)
		}
	}
	return blocks
}

// add takes the next line of a block.
func (b *block) add(line string) error {
	kind, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
	switch kind {
	case "$":
		b.command = rest
	case "<", "?":
		b.stdin += rest + "\n"
		b.typed = kind == "?"
	case "~":
		b.until = rest
	case "+":
		b.answers = append(b.answers, rest)
	case ">":
		b.requests = append(b.requests, rest)
	case "1":
		b.stdout += rest + "\n"
	case "2":
		b.stderr += rest + "\n"
	case "=":
		var err error
		b.status, err = strconv.Atoi(rest)
		return err
	case "", "#":
		b.comment += line
	default:
		return strconv.ErrSyntax
	}
	return nil
}

func writeBlocks(t *testing.T, path string, blocks []block) {
	t.Helper()
	var text strings.Builder
	for i := range blocks {
		text.WriteString(blocks[i].String())
	}
	if err := os.WriteFile(path, []byte(text.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// String returns a block as add reads it.
func (b *block) String() string {
	var text strings.Builder
	text.WriteString(b.comment)
	if b.command == "" {
		return text.String()
	}
	lines := func(kind, lines string) {
		for line := range strings.Lines(lines) {
			line, whole := strings.CutSuffix(line, "\n")
			if !whole {
				line += `\ without an end`
			}
			text.WriteString(strings.TrimRight(kind+" "+line, " ") + "\n")
		}
	}
	lines("$", b.command+"\n")
	if b.typed {
		lines("?", b.stdin)
	} else {
		lines("<", b.stdin)
	}
	if b.until != "" {
		lines("~", b.until+"\n")
	}
	for i := range max(len(b.requests), len(b.answers)) {
		if i < len(b.requests) {
			lines(">", b.requests[i]+"\n")
		}
		if i < len(b.answers) {
			lines("+", b.answers[i]+"\n")
		}
	}
	lines("1", b.stdout)
	lines("2", b.stderr)
	lines("=", strconv.Itoa(b.status)+"\n")
	return text.String()
}

// words returns the variables and the arguments of a command, with what show puts in the
// place of its names in braces.
func (b *block) words(show *strings.Replacer) (env, args []string) {
	words := shellWords(show.Replace(b.command))
	for i, word := range words {
		if word == program {
			return slices.Clip(words[:i]), words[i+1:]
		}
	}
	return nil, nil
}
