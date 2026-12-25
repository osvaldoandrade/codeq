package pebble

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

// stateKeys says for the beginning of every key of the replicated state what it
// is about. A restore brings all of them back, except those about the cluster.
var stateKeys = map[string]string{
	"codeq/_cluster":         aboutTheCluster,
	"codeq/__health__":       "nothing: it is only read, to see whether the store answers",
	"codeq/tasks/":           "a task",
	"codeq/results/":         "the result of a task",
	"codeq/idempo/":          "the task of an idempotency key",
	"codeq/dedupe/":          "the task of a deduplication key",
	"codeq/lease/":           "the worker that has a task",
	"codeq/ttl/":             "when a task ends",
	"codeq/q/":               "the tasks of a queue",
	"codeq/absolute/":        "a task with an absolute expiry",
	"codeq/absolute-refs/":   "the keys of such a task",
	"codeq/absolute-topics/": "the queues that have such tasks",
	"codeq/absolute-count":   "how many such tasks there are",
	"codeq/admin/":           "the beginning of all catalogs",
	"codeq/admin/topics/":    "a topic",
	subscriptionKeyPrefix:    "a subscription of a topic",
	"codeq/admin/schedules/": "a schedule",
	"codeq/admin/queues/":    "the pause of a queue",
	"codeq/admin/audit/":     "what an administrator did",
	"codeq/admin/members/":   aboutTheCluster,
	"codeq/sub/":             "a worker subscription of an older release",
	"codeq/sub_event/":       "the worker subscriptions of a command, as above",
	"codeq/sub_throttle/":    "when a worker was called, as above",
	"codeq/sub_rr/":          "whose turn it is among workers, as above",
	"codeq/outbox/body/":     "what a callback says",
	"codeq/outbox/content/":  "what a callback says until the deadline of its task",
	"codeq/outbox/due/":      "a callback that has to be sent",
	"codeq/outbox/failed/":   "a callback that was given up",
	"codeq/q0":               "the end of the queues",
	statestream.Prefix:       "the beginning of the state",
}

const aboutTheCluster = "the cluster: which one it is, or which nodes it has"

// Whoever adds a kind of key has to say here what it is about. One that names a
// node of the cluster, by its ID or its address, belongs into clusterKeys as
// well: a cluster that is restored would otherwise look for the nodes of the old
// one.
func TestEveryKeyOfTheStateIsKnownToARestore(t *testing.T) {
	found := map[string]string{}
	for _, source := range []string{".", "../../queuekey", "../../statestream", "../../../raft"} {
		for _, key := range keysIn(t, source) {
			found[key] = source
		}
	}
	for key := range stateKeys {
		if _, ok := found[key]; !ok {
			t.Errorf("stateKeys has %q, and nothing writes such a key", key)
		}
	}
	for key, source := range found {
		about, known := stateKeys[key]
		if !known {
			t.Errorf("the package in %s writes keys that begin with %q: add them to stateKeys, and to clusterKeys if they name a node", source, key)
			continue
		}
		if want := about == aboutTheCluster; DescribesCluster([]byte(key)) != want {
			t.Errorf("a restore leaves out %q: %v, want %v (%s)", key, !want, want, about)
		}
	}
}

// keysIn returns the strings in a package that begin like a key of the state,
// written as one string or as a constant and the rest.
func keysIn(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	constants := map[string]string{}
	inspect := func(visit func(ast.Node)) {
		for _, file := range files {
			ast.Inspect(file, func(n ast.Node) bool {
				visit(n)
				return true
			})
		}
	}
	inspect(func(n ast.Node) {
		if spec, ok := n.(*ast.ValueSpec); ok {
			for i, value := range spec.Values {
				if s, ok := text(value); ok {
					constants[spec.Names[i].Name] = s
				}
			}
		}
	})
	var keys []string
	add := func(s string, ok bool) {
		if ok && strings.HasPrefix(s, statestream.Prefix) {
			keys = append(keys, s)
		}
	}
	inspect(func(n ast.Node) {
		switch n := n.(type) {
		case *ast.BinaryExpr:
			if name, ok := n.X.(*ast.Ident); ok {
				rest, ok := text(n.Y)
				add(constants[name.Name]+rest, ok)
			}
		case *ast.BasicLit:
			add(text(n))
		}
	})
	return keys
}

// text returns the value of a string literal.
func text(e ast.Expr) (string, bool) {
	literal, ok := e.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(literal.Value)
	return s, err == nil
}
