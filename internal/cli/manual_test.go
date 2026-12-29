package cli

import (
	"cmp"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// madeBelow is what docs/cli.md has between the part that is written by hand and the one
// that the help of the commands makes.
const madeBelow = "<!-- What follows is made from the help of the commands. Change that, and run\n" +
	"     go test ./internal/cli -run TestTheManual -update -->\n"

// manual returns the two parts of docs/cli.md.
func manual(t *testing.T) (byHand, made string) {
	t.Helper()
	page, err := os.ReadFile(shipped.Path("docs", "cli.md"))
	if err != nil {
		t.Fatal(err)
	}
	byHand, made, found := strings.Cut(string(page), madeBelow)
	if !found {
		t.Fatalf("docs/cli.md does not have\n%s", madeBelow)
	}
	return byHand, made
}

// docs/cli.md describes the commands as their help does.
func TestTheManualSaysWhatTheHelpSays(t *testing.T) {
	byHand, made := manual(t)
	now := reference(t)
	if *update {
		if err := os.WriteFile(shipped.Path("docs", "cli.md"), []byte(byHand+madeBelow+now), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if made == now {
		return
	}
	const stale = "docs/cli.md is stale. Run\n  go test ./internal/cli -run TestTheManual -update\n"
	is, should := strings.Split(made, "\n"), strings.Split(now, "\n")
	for i := range min(len(is), len(should)) {
		if is[i] != should[i] {
			t.Fatalf("%sIt says\n  %s\nand the help makes\n  %s", stale, is[i], should[i])
		}
	}
	t.Error(stale)
}

// reference returns the part of docs/cli.md that the help makes.
func reference(t *testing.T) string {
	t.Helper()
	root, _ := newRootCmd()
	prose := markdown(root)
	var table, sections strings.Builder
	for _, cmd := range below(root) {
		if cmd.HasSubCommands() && cmd.Long == "" {
			continue // there is nothing to say about it
		}
		name := cmd.CommandPath()
		fmt.Fprintf(&sections, "\n### %s\n\n%s\n", name, prose(cmp.Or(cmd.Long, cmd.Short+".")))
		if cmd.HasSubCommands() {
			continue
		}
		fmt.Fprintf(&table, "| [`%s`](#%s) | %s |\n", name, strings.ReplaceAll(name, " ", "-"), cmd.Short)
		fmt.Fprintf(&sections, "\n```bash\n%s\n```\n\n```text\n%s\n", cmd.Example, cmd.UseLine())
		if flags := cmd.LocalFlags().FlagUsages(); flags != "" {
			sections.WriteString("\n" + flags)
		}
		sections.WriteString("```\n")
	}
	return "\n## Commands\n\n| Command | What it does |\n|---|---|\n" + table.String() +
		"\nEach of them takes these flags as well:\n\n```text\n" + root.PersistentFlags().FlagUsages() + "```\n" +
		sections.String() + requestsAndScopes(t, root)
}

// markdown returns a function that makes Markdown of a text of the help. A flag, a command
// and whatever else stands for itself becomes code.
func markdown(root *cobra.Command) func(text string) string {
	var commands []string
	for _, cmd := range below(root) {
		commands = append(commands, strings.ReplaceAll(cmd.CommandPath(), " ", `\s`)) // a line can end in it
	}
	slices.SortFunc(commands, func(a, b string) int { return len(b) - len(a) }) // the longest one that fits
	code := regexp.MustCompile(`\b(?:` + strings.Join(commands, "|") + `|codeq-server restore|raft\.join)\b` +
		`|--[a-z][a-z-]*|CODEQ_[A-Z_]+|codeq:[a-z:]*[a-z]|~/[\w./]*\w|\{\{\w+\}\}|<[^<>]+>(?::<[^<>]+>)?`)
	page := regexp.MustCompile(`docs/([\w-]+\.md)`)
	return func(text string) string {
		paragraphs := strings.Split(text, "\n\n")
		for i, p := range paragraphs {
			if strings.HasPrefix(p, "  ") {
				paragraphs[i] = "```text\n" + strings.ReplaceAll(p[2:], "\n  ", "\n") + "\n```"
				continue
			}
			paragraphs[i] = page.ReplaceAllString(code.ReplaceAllString(p, "`$0`"), "[docs/$1]($1)")
		}
		return strings.Join(paragraphs, "\n\n")
	}
}

// requestsAndScopes returns a table with the requests of each command, which the transcript
// has, and with the scopes that they need, which the OpenAPI document has. A route that is
// not in the document yet is not in the table either.
func requestsAndScopes(t *testing.T, root *cobra.Command) string {
	t.Helper()
	document := openapi.API(t)
	rows := map[*cobra.Command][]string{}
	add := func(args []string, requests ...string) {
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatal(err)
		}
		for _, request := range requests {
			method, path, _, _ := parts(request)
			o := document.Find(method, path)
			if o == nil {
				continue
			}
			row := fmt.Sprintf("| `%s` | `%s %s` | %s |\n", cmd.CommandPath(), o.Method, o.Path, scopes(o))
			if !slices.Contains(rows[cmd], row) {
				rows[cmd] = append(rows[cmd], row)
			}
		}
	}
	for _, b := range readBlocks(t, transcripts) {
		if b.command == "" || b.status != 0 { // it can be about a mistake
			continue
		}
		if b.typed { // the numbers in a question are not necessary
			b.requests = slices.DeleteFunc(b.requests, func(request string) bool { return strings.HasPrefix(request, http.MethodGet) })
		}
		_, args := b.words(strings.NewReplacer())
		add(args, b.requests...)
	}
	add([]string{nameWorker, "start"}, aClaim, endOfATask[ackAbandon], endOfATask[ackComplete], endOfATask[ackNack])

	var table strings.Builder
	table.WriteString("\n## Requests and scopes\n\n" +
		"A token needs one of the scopes in a row for the request in it, and [Scopes](security/scopes.md) says what else\n" +
		"each of them opens. With `--all-tenants` a list needs `codeq:operator`, and without it one of the others.\n\n" +
		"| Command | Request | Scope |\n|---|---|---|\n")
	for _, cmd := range leaves(root) {
		table.WriteString(strings.Join(rows[cmd], ""))
	}
	return table.String()
}

// scopes returns the scopes of which a token needs one for an operation.
func scopes(o *openapi.Operation) string {
	if len(o.Security) == 0 {
		return "none, and no token"
	}
	var all []string
	for _, tokens := range o.Security {
		for _, names := range tokens {
			if len(names) == 0 {
				return "none"
			}
			all = append(all, "`"+strings.Join(names, "` and `")+"`")
		}
	}
	if last := len(all) - 1; last > 0 {
		all = []string{strings.Join(all[:last], ", "), all[last]}
	}
	return strings.Join(all, " or ")
}

// The output in the part that is written by hand is what a test has seen a command print.
func TestTheManualShowsWhatTheCommandsPrint(t *testing.T) {
	byHand, _ := manual(t)
	seen, err := os.ReadFile(transcripts)
	if err != nil {
		t.Fatal(err)
	}
	shown := 0
	for _, match := range inCode.FindAllStringSubmatch(byHand, -1) {
		if match[1] != "text" {
			continue
		}
		for line := range strings.Lines(match[2]) {
			if strings.HasPrefix(line, "$ ") {
				continue // TestTheCommandsInTheDocuments looks at the commands
			}
			shown++
			if line = strings.TrimSpace(line); !strings.Contains(string(seen), " "+line) {
				t.Errorf("docs/cli.md has the line %q, and %s does not", line, transcripts)
			}
		}
	}
	if shown == 0 {
		t.Error("docs/cli.md shows no output")
	}
}

var (
	// inCode matches the code in a page: a block with its language, or a part of a line.
	inCode = regexp.MustCompile("(?ms)^ *```+(\\w*)\n(.*?)^ *```+|`([^`]+)`")
	// shellWord matches a word of a shell with the quotes in it, and quoted a part in quotes.
	shellWord = regexp.MustCompile(`(?:'[^']*'|"[^"]*"|[^\s'"])+`)
	quoted    = regexp.MustCompile(`'([^']*)'|"([^"]*)"`)
	// noArgument matches a word that ends the arguments of a command, and before what can
	// stand in front of its name.
	noArgument = regexp.MustCompile(`^(?:[|&;]+|\d?[<>]+(?:&\d)?|<<-?['"]?\w+['"]?|#.*)$`)
	before     = regexp.MustCompile(`^(?:\$|\w+=.*)$`)
)

// calls returns the arguments of every call of codeq in a script.
func calls(script string) [][]string {
	var all [][]string
	for line := range strings.Lines(strings.ReplaceAll(script, "\\\n", " ")) {
		var words []string
		for _, word := range append(shellWord.FindAllString(line, -1), ";") {
			if !noArgument.MatchString(word) {
				words = append(words, quoted.ReplaceAllString(word, "$1$2"))
				continue
			}
			for len(words) > 0 && before.MatchString(words[0]) {
				words = words[1:]
			}
			if len(words) > 0 && strings.TrimPrefix(words[0], "./") == program {
				all = append(all, words[1:])
			}
			words = nil
			if strings.HasPrefix(word, "#") {
				break
			}
		}
	}
	return all
}

// check returns what is wrong with the arguments of a call of codeq. One that is not whole
// need not have everything that the command asks for.
func check(args []string, whole bool) error {
	if slices.Equal(args, []string{"<command>", "--help"}) {
		return nil
	}
	root, _ := newRootCmd()
	root.InitDefaultCompletionCmd()
	cmd, rest, err := root.Find(args)
	if err != nil {
		return err
	}
	cmd.InitDefaultHelpFlag()
	cmd.InitDefaultVersionFlag()
	if err := cmd.ParseFlags(rest); err != nil {
		return err
	}
	if help, _ := cmd.Flags().GetBool("help"); help || !whole && !cmd.HasSubCommands() {
		return nil
	}
	return cmp.Or(cmd.ValidateArgs(cmd.Flags().Args()), cmd.ValidateRequiredFlags(), cmd.ValidateFlagGroups())
}

// Every command has an example, which is one of this command and lacks nothing.
func TestTheExamplesInTheHelp(t *testing.T) {
	root, _ := newRootCmd()
	for _, cmd := range append(leaves(root), root) {
		examples := calls(cmd.Example)
		if len(examples) == 0 {
			t.Errorf("%s has no example", cmd.CommandPath())
		}
		for _, args := range examples {
			if err := check(args, true); err != nil {
				t.Errorf("%s has the example %q: %v", cmd.CommandPath(), args, err)
			}
			if found, _, _ := root.Find(args); found != cmd && cmd != root {
				t.Errorf("%s has the example %q, which is another command", cmd.CommandPath(), args)
			}
		}
	}
}

// written matches the file that an example writes for the command after it.
var written = regexp.MustCompile(`(?m)^echo '(.*)' > (\S+)$`)

// The files that the help shows are ones that the commands take.
func TestTheFilesInTheHelp(t *testing.T) {
	root, _ := newRootCmd()
	shown := 0
	for _, cmd := range leaves(root) {
		if cmd.Flags().Lookup("file") == nil {
			continue
		}
		shown++
		call := calls(cmd.Example)[0]
		text, name := "", call[len(call)-1]
		if match := written.FindStringSubmatch(cmd.Example); match != nil {
			text, name = match[1], match[2]
		} else {
			_, text, _ = strings.Cut(cmd.Long, ":\n\n") // the documents, which are indented
			text, _, _ = strings.Cut(strings.ReplaceAll("\n"+text, "\n  ", "\n"), "\n\n")
		}
		withoutSettings(t)
		t.Chdir(t.TempDir())
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		none, stored := `404 {"error":"not_found","message":"there is none"}`, `201 {"version":1}`
		documents := 1 + strings.Count(text, "\n---\n")
		server := &node{replies: replies(t, append(slices.Repeat([]string{none}, documents), stored)...)}
		var done ended
		synctest.Test(t, func(t *testing.T) { done = shell{node: server}.run(t, call) })
		if n := strings.Count(done.stdout, " created, version 1\n"); done.status != 0 || n != documents {
			t.Errorf("the example of %s has made %d of %d things: %+v", cmd.CommandPath(), n, documents, done)
		}
	}
	if shown < 4 {
		t.Errorf("%d commands take a file", shown)
	}
}

// The commands in the documents exist, with the flags that they have there. A document that
// is about other releases as well is left out.
func TestTheCommandsInTheDocuments(t *testing.T) {
	aboutOtherReleases := []string{"CHANGELOG.md", "UPGRADING.md", "changelog.d", "adr", "roadmap-1.0.md", "wiki-review.md"}
	prompt := regexp.MustCompile(`(?m)^ *\$ .*$`)
	repository, seen := shipped.Path(), 0
	err := filepath.WalkDir(repository, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		left := slices.Contains(aboutOtherReleases, name)
		if entry.IsDir() {
			if left || path != repository && strings.HasPrefix(name, ".") || slices.Contains([]string{"bin", "tmp", "node_modules"}, name) {
				return fs.SkipDir
			}
			return nil
		}
		if left || filepath.Ext(name) != ".md" {
			return nil
		}
		page, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, match := range inCode.FindAllStringSubmatch(string(page), -1) {
			language, script, inText := match[1], match[2], match[3]
			if !slices.Contains([]string{"", "bash", "sh", "shell", "console"}, language) {
				script = strings.Join(prompt.FindAllString(script, -1), "\n") // of an output
			}
			for _, args := range calls(script + strings.ReplaceAll(inText, "\n", " ")) {
				seen++
				if err := check(args, inText == ""); err != nil {
					t.Errorf("%s has the command codeq %q: %v", strings.TrimPrefix(path, repository), args, err)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 100 {
		t.Errorf("the documents have %d commands", seen)
	}
}
