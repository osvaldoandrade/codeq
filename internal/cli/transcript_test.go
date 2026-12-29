package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
)

var update = flag.Bool("update", false, "write the files that the tests compare with")

// transcripts has every command that talks to a server, with what it sends and prints.
const transcripts = "testdata/commands.txt"

// Each command sends what the file says, and prints what the file says when the server
// answers like that.
func TestEveryCommand(t *testing.T) {
	blocks := readBlocks(t, transcripts)
	for i := range blocks {
		b := &blocks[i]
		if b.command == "" {
			continue
		}
		t.Run(b.command, func(t *testing.T) {
			now := b.again(t)
			if *update {
				*b = now
			} else if now.String() != b.String() {
				t.Errorf("now this is\n%s\nand not\n%s", &now, b)
			}
		})
	}
	if *update {
		writeBlocks(t, transcripts, blocks)
	}
}

// again runs the command of a block, with more arguments, against a server in memory that
// gives the same answers. It returns the block with what the command does now.
func (b block) again(t *testing.T, more ...string) block {
	t.Helper()
	withoutSettings(t)
	t.Chdir(t.TempDir())
	env, args := b.words(strings.NewReplacer())
	for _, variable := range env {
		name, value, _ := strings.Cut(variable, "=")
		t.Setenv(name, value)
	}
	server := &node{replies: replies(t, b.answers...)}
	synctest.Test(t, func(t *testing.T) {
		b.ended = shell{node: server, stdin: b.stdin, typed: b.typed, until: b.until}.run(t, append(args, more...))
	})
	b.requests = server.requests()
	for i, request := range b.requests {
		b.requests[i] = b.withoutNewIDs(request)
	}
	b.fold()
	b.stdout, b.stderr = b.withoutNewIDs(b.stdout), b.withoutNewIDs(b.stderr)
	return b
}

// someID matches an ID as the clients make them.
var someID = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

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
func (b *block) fold() {
	first := len(b.answers)
	if first == 0 || len(b.requests) < first+2 {
		return
	}
	if same := b.requests[first-1]; !slices.ContainsFunc(b.requests[first:], func(request string) bool { return request != same }) {
		b.requests = append(b.requests[:first], "the same, again and again")
	}
}

// laterRoutes are the routes that the OpenAPI document does not have yet, or not with all
// of their parameters. They come with other changes, and a test fails when an entry is not
// needed any more.
var laterRoutes = []string{"GET /v1/codeq/whoami"}

// The commands ask for nothing that the API does not have, and the answers of the server in
// memory are ones that codeQ gives.
func TestTheTranscriptFitsTheAPI(t *testing.T) {
	document := openapi.API(t)
	fitting := map[string]bool{}
	for _, b := range readBlocks(t, transcripts) {
		for i, answer := range b.answers {
			if i == len(b.requests) {
				t.Errorf("codeq has not asked for all of the answers to\n%s", &b)
				break
			}
			route, err := fits(document, b.requests[i], answer)
			later := slices.IndexFunc(laterRoutes, func(pattern string) bool {
				same, _ := path.Match(pattern, route)
				return same
			})
			switch {
			case later < 0 && err != nil:
				t.Errorf("%s\n%v", &b, err)
			case later >= 0:
				before, seen := fitting[laterRoutes[later]]
				fitting[laterRoutes[later]] = err == nil && (before || !seen)
			}
		}
	}
	for _, route := range laterRoutes {
		if fits, seen := fitting[route]; fits || !seen {
			t.Errorf("%s fits the document (%v) or has no command (%v): take it out of laterRoutes", route, fits, !seen)
		}
	}
}

// parts returns the method, the path, the query and the body of a request, as a block has
// it.
func parts(request string) (method, path string, query url.Values, body string) {
	method, rest, _ := strings.Cut(request, " ")
	target, body, _ := strings.Cut(rest, " ")
	path, encoded, _ := strings.Cut(target, "?")
	query, _ = url.ParseQuery(encoded)
	return method, path, query, body
}

// ofALaterRelease is what a server of a later release adds to a resource in one block.
const ofALaterRelease = `,"moonPhase":"full"`

// named returns text with a name in the place of each {id}, which has a meaning in YAML and
// breaks the rule for IDs.
func named(text string) string { return strings.ReplaceAll(text, "{id}", "a-new-id") }

// fits returns the route of a request, and what is wrong with it and with its answer by the
// OpenAPI document. A request that the server refuses need not be right, an answer that is no
// JSON is not one of codeQ, and a server that does not know the route has another document.
func fits(document *openapi.Document, request, answer string) (route string, err error) {
	method, path, query, body := parts(named(request))
	route = method + " " + path
	o := document.Find(method, path)
	if o == nil {
		return route, fmt.Errorf("the document has no %s", route)
	}
	if strings.Contains(answer, "no such route") {
		return route, nil
	}
	first, said, _ := strings.Cut(answer, " ")
	said = strings.Replace(said, ofALaterRelease, "", 1)
	status, _ := strconv.Atoi(first)
	var errs []error
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		if o.ID == "listQueues" {
			query.Del("format") // only a server of v0.8.0 looks at it
		}
		errs = append(errs, o.CheckRequest(query, []byte(body)))
	}
	if status > 0 && status/100 != 3 && (said == "" || json.Valid([]byte(said))) {
		header := (&reply{status: status, body: said}).header()
		if o.ID == "getVersion" {
			header.Set("Cache-Control", "no-store") // which no command looks at
		}
		errs = append(errs, o.CheckResponse(status, header, []byte(said)))
	}
	return route, errors.Join(errs...)
}

const (
	forProbes  = "Kubernetes and load balancers ask for it"
	forWorkers = "it belongs to a worker with a handler, which uses a client"
	forTrying  = "codeq worker start is for trying things out"
	forTopics  = "a subscription cannot have it"
)

// withoutCommand are the operations of the API that no command calls, and why.
var withoutCommand = map[string]string{
	"getHealth": forProbes, "getLiveness": forProbes, "getReadiness": forProbes, "getRaftReadiness": forProbes,
	"createTasks": "a program with many tasks uses a client",
	"claimTasks":  forWorkers, "submitResults": forWorkers, "heartbeatTask": forWorkers, "reportProgress": forWorkers,
	"abandonTask": "codeq worker start gives a task back with a delay, which is another operation",
}

// withoutFlag are the parameters and the fields that no command sends, and why.
var withoutFlag = map[string]string{
	"getTaskResult waitSeconds": "a command looks once",
	"nackTask backoff":          forTrying, "nackTask retryable": forTrying,
	"submitResult workerId": forTrying, "submitResult artifacts": forTrying, "submitResult error": forTrying,
	"putTopicSubscription absoluteExpiry": forTopics, "putTopicSubscription visibilityFloor": forTopics,
}

// A route of the API without a command fails the test, and so does a parameter or a field
// that no command can send.
func TestEveryRouteHasACommand(t *testing.T) {
	document := openapi.API(t)
	requests := slices.Collect(maps.Values(endOfATask))
	requests = append(requests, aClaim)
	for _, b := range readBlocks(t, transcripts) {
		requests = append(requests, b.requests...)
	}
	sent := map[string]map[string]bool{} // by operation, the names in the requests
	for _, request := range requests {
		method, path, query, body := parts(request)
		o := document.Find(method, path)
		if o == nil {
			continue // TestTheTranscriptFitsTheAPI knows about it
		}
		names := sent[o.ID]
		if names == nil {
			names = map[string]bool{}
			sent[o.ID] = names
		}
		for name := range query {
			name, _, _ = strings.Cut(name, ".")
			names[name] = true
		}
		var fields map[string]json.RawMessage
		_ = json.Unmarshal([]byte(body), &fields)
		for name := range fields {
			names[name] = true
		}
	}
	unknown, unknownFlags := maps.Clone(withoutCommand), maps.Clone(withoutFlag)
	for _, o := range document.Operations {
		delete(unknown, o.ID)
		names, called := sent[o.ID]
		switch _, without := withoutCommand[o.ID]; {
		case o.Deprecated || without && !called:
			continue
		case without:
			t.Errorf("a command calls %s: take it out of withoutCommand", o.ID)
			continue
		case !called:
			t.Errorf("no command calls %s, %s %s", o.ID, o.Method, o.Path)
			continue
		}
		for _, name := range namesOf(o) {
			_, without := withoutFlag[o.ID+" "+name]
			if without == names[name] {
				t.Errorf("%s: that a command sends %s is %v, and withoutFlag has it is %v", o.ID, name, names[name], without)
			}
			delete(unknownFlags, o.ID+" "+name)
		}
	}
	if len(unknown)+len(unknownFlags) > 0 {
		t.Errorf("the API does not have %v and %v", unknown, unknownFlags)
	}
}

// namesOf returns the parameters in the query of an operation and the fields of its body.
func namesOf(o *openapi.Operation) []string {
	var names []string
	for _, p := range o.Parameters {
		if p.In == "query" {
			names = append(names, p.Name)
		}
	}
	if o.Request != nil {
		for name := range openapi.Fields(o.Request.Schema) {
			names = append(names, name)
		}
	}
	return names
}

// elsewhere are the commands that need no server, or a real one, and the test that they
// have.
var elsewhere = []string{
	"codeq install", // install_test.go
}

// below returns the commands below cmd, each group before the commands in it.
func below(cmd *cobra.Command) []*cobra.Command {
	var all []*cobra.Command
	for _, sub := range cmd.Commands() {
		all = append(append(all, sub), below(sub)...)
	}
	return all
}

// leaves returns the commands below cmd that do something.
func leaves(cmd *cobra.Command) []*cobra.Command {
	return slices.DeleteFunc(below(cmd), (*cobra.Command).HasSubCommands)
}

func TestEveryCommandHasATest(t *testing.T) {
	var tested []string
	for _, file := range []string{transcripts, recordings} {
		for _, b := range readBlocks(t, file) {
			tested = append(tested, b.command+" ")
		}
	}
	root, _ := newRootCmd()
	for _, cmd := range leaves(root) {
		if !slices.Contains(elsewhere, cmd.CommandPath()) && !slices.ContainsFunc(tested, func(line string) bool {
			_, args := (&block{command: line}).words(strings.NewReplacer())
			found, _, err := root.Find(args)
			return err == nil && found == cmd
		}) {
			t.Errorf("no block of %s or %s runs %s", transcripts, recordings, cmd.CommandPath())
		}
	}
}

// A command whose help says that -o json is the answer of the server prints that byte for
// byte, and as YAML it says the same.
func TestTheAnswerIsPrintedAsItIs(t *testing.T) {
	promised, kept := map[string]bool{}, map[string]bool{}
	for _, b := range readBlocks(t, transcripts) {
		_, args := b.words(strings.NewReplacer())
		root, _ := newRootCmd()
		cmd, _, err := root.Find(args)
		if err != nil || b.command == "" {
			continue
		}
		output := cmd.Flags().Lookup(flagOutput)
		if output == nil || !strings.Contains(output.Usage, "the answer of the server as it is") {
			continue
		}
		promised[cmd.CommandPath()] = true
		if b.status != 0 || !b.oneAnswer() {
			continue
		}
		kept[cmd.CommandPath()] = true
		_, answer, _ := strings.Cut(b.answers[len(b.answers)-1], " ")
		if got := b.again(t, "-o", "json"); got.stdout != answer+"\n" {
			t.Errorf("%s -o json printed\n%swant\n%s", b.command, got.stdout, answer)
		}
		sameValue(t, b.command, b.again(t, "-o", "yaml").stdout, answer)
	}
	for command := range promised {
		if !kept[command] {
			t.Errorf("%s has no block with a single answer in %s", command, transcripts)
		}
	}
}

// oneAnswer reports whether the command prints what the server has answered to one request.
// A list of several pages is put together, and so is a change in several steps.
func (b *block) oneAnswer() bool {
	n := len(b.requests)
	if n < 2 || n != len(b.answers) {
		return n == len(b.answers)
	}
	method, path, _, _ := parts(b.requests[n-1])
	before, same, _, _ := parts(b.requests[n-2])
	return method != before || path != same
}

// sameValue fails the test when a text in YAML does not have the value of one in JSON.
func sameValue(t *testing.T, command, inYAML, inJSON string) {
	t.Helper()
	var printed, answered any
	if err := errors.Join(yaml.Unmarshal([]byte(named(inYAML)), &printed), json.Unmarshal([]byte(named(inJSON)), &answered)); err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	encoded, err := json.Marshal(printed)
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	var again any
	if err := json.NewDecoder(bytes.NewReader(encoded)).Decode(&again); err != nil || !reflect.DeepEqual(again, answered) {
		t.Errorf("%s -o yaml printed\n%s(%v), which is not\n%s", command, inYAML, err, inJSON)
	}
}

// A table has a head, and can be read at a terminal with 80 columns. Only the last column
// can be longer, because nothing is cut off.
func TestTheTablesFitIntoATerminal(t *testing.T) {
	tables := 0
	for _, b := range readBlocks(t, transcripts) {
		var last int // where the last column begins
		for line := range strings.Lines(b.stdout) {
			line = strings.TrimSuffix(line, "\n")
			if isHead(line) {
				last = strings.LastIndex(line, "  ") + 2
				tables++
			}
			if last > 1 && last >= 80 {
				t.Errorf("%s: the last column begins at %d, after %q", b.command, last, line)
			}
			if last > 1 && utf8.RuneCountInString(line) > last && line[last-1] != ' ' {
				t.Errorf("%s: the line %q is not in its columns", b.command, line)
			}
		}
	}
	if tables < 20 {
		t.Errorf("found %d tables", tables)
	}
}

// isHead reports whether a line is the first one of a table.
func isHead(line string) bool {
	return strings.Contains(line, "  ") && strings.ToUpper(line) == line && !strings.ContainsAny(line, "0123456789{")
}
