// Package cli runs the command line as a process, and compares what it sends and prints with
// the transcript of every command. CODEQ_CLI_BIN is the command line to test, and without it
// that is the one of this repository.
package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

const (
	// aToken is the token of the commands.
	aToken = "secret-token"
	// home is the server that the command line asks when nobody says which one.
	home = "http://localhost:8080"
	// longest is how long a command can take. The longest wait without a flag is 30 s.
	longest = 2 * time.Minute
	// patient names the environment variable that also runs the commands that wait for
	// minutes.
	patient = "CODEQ_CLI_PATIENT"
)

// Each command sends what the transcript says, and prints what it says when the server
// answers like that.
func TestEveryCommand(t *testing.T) {
	blocks := readBlocks(t, shipped.Path("internal", "cli", "testdata", "commands.txt"))
	if len(blocks) < 200 {
		t.Fatalf("the transcript has %d commands", len(blocks))
	}
	for _, b := range blocks {
		t.Run(fmt.Sprintf("line %d: %s", b.line, b.command), func(t *testing.T) {
			t.Parallel()
			limit := longest
			if strings.Contains(b.stderr, "not finished within 10m0s") {
				if os.Getenv(patient) == "" {
					t.Skipf("it takes ten minutes: set %s=1", patient)
				}
				limit = 12 * time.Minute
			}
			want := b.expected()
			if now := b.again(t, limit); now.String() != want.String() {
				t.Errorf("now this is\n%s\nand not\n%s", now, want)
			}
		})
	}
}

// expected returns the block as it looks from outside: nobody sees a request to a server that
// is not there, and how the system words a broken connection is not for codeQ to say.
func (b *block) expected() *block {
	want := *b
	if len(b.answers) > 0 && b.answers[0] == nobody {
		want.requests = b.requests[1:]
		if len(b.answers) == 1 {
			want.requests = nil
		}
	}
	want.stderr = plain(b.stderr)
	return &want
}

// again runs the command of a block against a server that gives the same answers. It returns
// the block with what the command does now.
func (b *block) again(t *testing.T, limit time.Duration) *block {
	t.Helper()
	env, args := b.words()
	answers, gone := b.answers, ""
	if len(answers) > 0 && answers[0] == nobody {
		answers, gone = answers[1:], "http://"+node.Addresses(t, 1)[0]
	}
	s := startServer(t, answersOf(t, answers...))

	// The command line asks localhost:8080, or who the transcript names. Here others have
	// these places, and nobody listens at the one of a server that is gone.
	at, named := slices.Index(args, "--base-url"), home
	if at >= 0 {
		named = args[at+1]
	}
	var real []string
	var names []string
	for i, name := range strings.Split(named, ",") {
		place := s.URL
		if i == 0 && gone != "" {
			place = gone
		}
		if !strings.HasPrefix(name, "http") {
			place = name // it is wrong, and asks nobody
		}
		real, names = append(real, place), append(names, place, name)
	}
	if at >= 0 {
		args[at+1] = strings.Join(real, ",")
	} else {
		args = append([]string{"--base-url", real[0]}, args...)
	}
	args = append([]string{"--producer-token", aToken}, args...)

	now := b.run(t, limit, env, args)
	if strings.Contains(now.stdout+now.stderr, aToken) {
		t.Errorf("the command shows the token:\n%s%s", now.stdout, now.stderr)
	}
	back := strings.NewReplacer(names...) // the places first, then what the transcript calls them
	now.stdout, now.stderr = b.withoutNewIDs(back.Replace(now.stdout)), b.withoutNewIDs(plain(back.Replace(now.stderr)))
	for _, request := range s.requests() {
		now.requests = append(now.requests, b.withoutNewIDs(request))
	}
	now.fold(len(answers))
	return now
}

// run runs the command line with no environment but env and what it needs.
func (b *block) run(t *testing.T, limit time.Duration, env, args []string) *block {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	// #nosec G204 -- it is the command line that the one who runs the test has chosen.
	command := exec.CommandContext(ctx, node.CommandLine(t), args...)
	command.Dir = t.TempDir()
	command.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CODEQ_CONFIG_DIR=" + t.TempDir(), "GOCOVERDIR=" + t.TempDir()}, env...)
	now := &block{}
	var stdout, stderr strings.Builder
	command.Stdout = &stdout
	if b.typed {
		said := typeAt(t, command, b.stdin)
		now.stdout, now.stderr = stdout.String(), spinner.ReplaceAllString(said, "")
	} else {
		command.Stdin, command.Stderr = strings.NewReader(b.stdin), &stderr
		if command.Start() == nil {
			release := node.Guard(t, command)
			_ = command.Wait() // its state says how it has ended
			release()
		}
		now.stdout, now.stderr = stdout.String(), stderr.String()
	}
	if ctx.Err() != nil {
		t.Errorf("the command was ended after %s", limit)
	}
	if command.ProcessState == nil {
		t.Fatal("the command does not run")
	}
	now.status = command.ProcessState.ExitCode()
	return now
}

// withoutNewIDs returns text with {id} for each ID that neither the command nor the server
// has named.
func (b *block) withoutNewIDs(text string) string {
	return someID.ReplaceAllStringFunc(text, func(id string) string {
		if strings.Contains(b.command+strings.Join(b.answers, "\n"), id) {
			return id
		}
		return "{id}"
	})
}

// fold writes one line for requests that repeat the last one, and that have no answer of
// their own in the block. How many they are differs: a client that waits does not always
// wait equally long.
func (b *block) fold(first int) {
	if first == 0 || len(b.requests) < first+2 {
		return
	}
	if same := b.requests[first-1]; !slices.ContainsFunc(b.requests[first:], func(request string) bool { return request != same }) {
		b.requests = append(b.requests[:first], "the same, again and again")
	}
}

var (
	// broken is what a client says about a connection, up to the words of the system.
	broken = regexp.MustCompile(`(?im)(` + regexp.QuoteMeta(home) + `: ).*(connection reset by peer|connection refused).*$`)
	// noJSON is what it says about an answer or a payload, up to the words of its JSON library.
	noJSON = regexp.MustCompile(`(?m)(the answer is not the JSON that was expected|invalid payload JSON): .+$`)
)

// spinner is what turns at a terminal while the command waits for the server: from where the
// cursor is hidden to where the line is empty again.
var spinner = regexp.MustCompile(`\x1b\[\?25l[^\n]*?\x1b\[\?25h\r?\x1b\[K`)

// plain returns text without the words that are not for codeQ to say.
func plain(text string) string {
	text = broken.ReplaceAllStringFunc(text, func(line string) string {
		said := broken.FindStringSubmatch(line)
		return said[1] + strings.ToLower(said[2])
	})
	return noJSON.ReplaceAllString(text, "$1: no JSON")
}
