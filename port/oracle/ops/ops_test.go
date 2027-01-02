package ops

import (
	"encoding/hex"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	Quiet()
	os.Exit(m.Run())
}

// stored returns the cases of port/vectors, by their subjects.
func stored(t *testing.T) map[string][]vector {
	t.Helper()
	version, err := os.ReadFile(filepath.Join("..", "..", "..", ".go-version"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "go" + strings.TrimSpace(string(version)); runtime.Version() != want {
		if os.Getenv("CI") != "" {
			t.Fatalf("this is %s, and the vectors are of %s", runtime.Version(), want)
		}
		t.Skipf("nothing was compared: this is %s, and the vectors are of %s", runtime.Version(), want)
	}
	paths, err := filepath.Glob(filepath.Join("..", "..", "vectors", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("there are no vectors: %v", err)
	}
	subjects := make(map[string][]vector, len(paths))
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Cases []vector `json:"cases"`
		}
		if err := json.Unmarshal(content, &file); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		subjects[strings.TrimSuffix(filepath.Base(path), ".json")] = file.Cases
	}
	return subjects
}

// TestVectors asks the questions of port/vectors, all subjects at the same time and in
// another order than the one in which they were written.
func TestVectors(t *testing.T) {
	for subject, cases := range stored(t) {
		t.Run(subject, func(t *testing.T) {
			for _, v := range slices.Backward(cases) {
				v.check(t)
			}
		})
	}
}

// vector is a case in a file of port/vectors.
type vector struct {
	Op      string `json:"op"`
	In      []text `json:"in"`
	Out     []text `json:"out"`
	Refusal []text `json:"refusal"`
	Panic   string `json:"panic"`
}

// text is a JSON string, or {"hex": "…"}.
type text []byte

// UnmarshalJSON reads both forms.
func (b *text) UnmarshalJSON(from []byte) (err error) {
	if from[0] == '"' {
		var content string
		err = json.Unmarshal(from, &content)
		*b = text(content)
		return err
	}
	var coded map[string]string
	if err = json.Unmarshal(from, &coded); err == nil {
		*b, err = hex.DecodeString(coded["hex"])
	}
	return err
}

func (v vector) check(t *testing.T) {
	t.Helper()
	in := make([][]byte, len(v.In))
	for i, field := range v.In {
		in[i] = field
	}
	answer, err := Ask(v.Op, in)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]byte
	want := v.Out
	switch {
	case answer.Panic != v.Panic:
		t.Errorf("%s %q panics with %q, want %q", v.Op, v.In, answer.Panic, v.Panic)
		return
	case (answer.Refusal != nil) != (v.Refusal != nil):
		t.Errorf("%s %q has the refusal %v, want %q", v.Op, v.In, answer.Refusal, v.Refusal)
		return
	case answer.Refusal != nil:
		want = v.Refusal
		got = [][]byte{[]byte(answer.Refusal.Code), []byte(answer.Refusal.Message), []byte(answer.Refusal.Field)}[:max(len(want), 2)]
	default:
		got = answer.Fields
	}
	if !slices.EqualFunc(got, want, func(a []byte, b text) bool { return string(a) == string(b) }) {
		t.Errorf("%s %q is %q, want %q", v.Op, v.In, got, want)
	}
}

// TestEveryOperationIsDescribed: a reader of a vector file, or of oracle -list, has
// nothing else to go by. Without a field of an answer there is only the refusal.
func TestEveryOperationIsDescribed(t *testing.T) {
	name := regexp.MustCompile(`^[a-z_]+\.[a-z0-9_]+$`)
	fields := regexp.MustCompile(`^([a-z0-9_]+(\.\.\.)?( |$))*$`)
	for _, op := range List() {
		if !name.MatchString(op.Name) || !fields.MatchString(op.In) || !fields.MatchString(op.Out) || op.From == "" || op.Do == nil {
			t.Errorf("%s(%s) -> %s, from %q", op.Name, op.In, op.Out, op.From)
		}
		if found, ok := Find(op.Name); !ok || found.Name != op.Name {
			t.Errorf("%s is not found", op.Name)
		}
	}
}

// TestNoQuestionIsTooBad puts fields of the wrong kind into every operation. Whatever
// it makes of them, it answers or says that the question makes no sense.
func TestNoQuestionIsTooBad(t *testing.T) {
	for _, op := range List() {
		count := len(strings.Fields(op.In))
		for _, field := range []string{"", "x", "-1", "null", "{}", "[]", "\xff", `"a"`} {
			answer, err := Ask(op.Name, slices.Repeat([][]byte{[]byte(field)}, count))
			if err == nil && answer.Fields == nil && answer.Refusal == nil && answer.Panic == "" {
				t.Errorf("%s has no answer to %d times %q", op.Name, count, field)
			}
		}
		if strings.HasSuffix(op.In, "...") {
			continue
		}
		if _, err := Ask(op.Name, make([][]byte, count+1)); err == nil {
			t.Errorf("%s takes a field too many", op.Name)
		}
	}
}

// TestLinksAreOnTheirOwn: see the description of the package.
func TestLinksAreOnTheirOwn(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		links, others := 0, 0
		for _, declared := range file.Decls {
			function, isFunction := declared.(*ast.FuncDecl)
			switch {
			case !isFunction:
			case function.Body == nil:
				links++
			default:
				others++
			}
		}
		if links > 0 && others > 0 {
			t.Errorf("%s has %d links and %d functions with a body", path, links, others)
		}
	}
}
