package cli

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// block is a command of the transcript, with what it did. The head of the file says how a
// block is written.
type block struct {
	line    int // where the command is
	command string
	// stdin are the lines of the standard input. typed says that somebody types them at a
	// terminal.
	stdin string
	typed bool
	// answers are those of the server, one after the other.
	answers []string

	// requests are what the command sent.
	requests       []string
	stdout, stderr string
	status         int
}

func readBlocks(t *testing.T, path string) []*block {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var blocks []*block
	last := &block{}
	number := 0
	for line := range strings.Lines(string(text)) {
		number++
		kind, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		switch kind {
		case "$":
			last = &block{line: number, command: rest}
			blocks = append(blocks, last)
		case "<", "?":
			last.stdin += rest + "\n"
			last.typed = kind == "?"
		case "+":
			last.answers = append(last.answers, rest)
		case ">":
			last.requests = append(last.requests, rest)
		case "1":
			last.stdout += rest + "\n"
		case "2":
			last.stderr += rest + "\n"
		case "=":
			if last.status, err = strconv.Atoi(rest); err != nil {
				t.Fatalf("%s:%d: %v", path, number, err)
			}
		case "", "#":
		default:
			t.Fatalf("%s:%d has the line %q", path, number, line)
		}
	}
	return blocks
}

// String returns what the command did, as the transcript has it.
func (b *block) String() string {
	var text strings.Builder
	lines := func(kind, lines string) {
		for line := range strings.Lines(lines) {
			line, whole := strings.CutSuffix(line, "\n")
			if !whole {
				line += `\ without an end`
			}
			text.WriteString(strings.TrimRight(kind+" "+line, " ") + "\n")
		}
	}
	for _, request := range b.requests {
		lines(">", request+"\n")
	}
	lines("1", b.stdout)
	lines("2", b.stderr)
	lines("=", strconv.Itoa(b.status)+"\n")
	return text.String()
}

// words returns the variables and the arguments of the command.
func (b *block) words() (env, args []string) {
	var words []string
	var word strings.Builder
	quoted, started := false, false
	for _, r := range b.command + " " {
		switch {
		case r == '\'':
			quoted, started = !quoted, true
		case unicode.IsSpace(r) && !quoted:
			if started {
				words = append(words, word.String())
			}
			word.Reset()
			started = false
		default:
			word.WriteRune(r)
			started = true
		}
	}
	at := slices.Index(words, "codeq")
	return words[:at], words[at+1:]
}
