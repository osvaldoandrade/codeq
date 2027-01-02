package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

func TestMain(m *testing.M) {
	ops.Quiet()
	os.Exit(m.Run())
}

// TestFiles is go run ./port/vectors -check.
func TestFiles(t *testing.T) {
	if err := checkToolchain(filepath.Join("..", "..", ".go-version")); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip("nothing was compared: ", err)
	}
	if err := run(".", true, subjects); err != nil {
		t.Fatal(err)
	}
}

func TestEveryDifferenceIsAProblem(t *testing.T) {
	some := slices.DeleteFunc(slices.Clone(subjects), func(s subject) bool { return s.name != "errors" && s.name != "messages" })
	dir := t.TempDir()
	if err := run(dir, false, some); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "errors.json")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(what, want string) {
		t.Helper()
		err := run(dir, true, some)
		if want == "" && err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%s: got %v, want %q", what, err, want)
		}
	}
	write := func(to string, content []byte) {
		t.Helper()
		if err := os.WriteFile(to, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check("the same files", "")
	for _, at := range []int{0, len(content) / 2, len(content) - 1} {
		changed := bytes.Clone(content)
		changed[at] ^= 1
		write(path, changed)
		check("another byte", "errors.json:")
	}
	write(path, content[:len(content)-1])
	check("a byte less", "errors.json:")
	write(path, content)
	write(filepath.Join(dir, "more.json"), nil)
	check("a file of no subject", "more.json belongs to no subject")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("no file", "errors.json")
}

// stored is a file as a reader of it sees it.
type stored struct {
	Cases []struct {
		Op string  `json:"op"`
		In []field `json:"in"`
		// Out is there for a question that the server answers with a result.
		Out []json.RawMessage `json:"out"`
	} `json:"cases"`
}

// field is a value as a reader of the file sees it.
type field []byte

// UnmarshalJSON reads a string, or the bytes of {"hex": "…"}.
func (f *field) UnmarshalJSON(text []byte) error {
	var coded struct {
		Hex string `json:"hex"`
	}
	if text[0] == '{' {
		err := json.Unmarshal(text, &coded)
		if err == nil {
			*f, err = hex.DecodeString(coded.Hex)
		}
		return err
	}
	var content string
	err := json.Unmarshal(text, &content)
	*f = field(content)
	return err
}

func readAll(t *testing.T) (files []stored) {
	t.Helper()
	for _, s := range subjects {
		content, err := os.ReadFile(s.name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var file stored
		if err := json.Unmarshal(content, &file); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		files = append(files, file)
	}
	return files
}

// TestEveryOperationHasAResult finds an operation that nobody has asked, or has asked
// with inputs that the server only refuses.
func TestEveryOperationHasAResult(t *testing.T) {
	answered := map[string]bool{}
	for _, file := range readAll(t) {
		for _, c := range file.Cases {
			answered[c.Op] = answered[c.Op] || c.Out != nil
		}
	}
	for _, op := range ops.List() {
		if !answered[op.Name] {
			t.Errorf("no case of %s has a result", op.Name)
		}
	}
}

// TestFuzzSeeds has the seeds of every fuzz target of the server.
func TestFuzzSeeds(t *testing.T) {
	known := map[string]bool{}
	for _, file := range readAll(t) {
		for _, c := range file.Cases {
			known[fmt.Sprintf("%s %q", c.Op, c.In)] = true
		}
	}
	for target, seeds := range fuzzSeeds() {
		for _, seed := range seeds {
			if name := fmt.Sprintf("%s %q", seed.op, seed.in); !known[name] {
				t.Errorf("no case for a seed of %s: %s", target, name)
			}
		}
	}
}
