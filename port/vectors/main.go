// Vectors writes what the Go server makes of chosen inputs into port/vectors, one
// file for each subject. The tests of the port to Rust compare with them.
//
//	GOTOOLCHAIN=go1.26.12 go run ./port/vectors          write the files
//	GOTOOLCHAIN=go1.26.12 go run ./port/vectors -check   fail when one of them is another
//
// The toolchain is the one of .go-version, with which the server is built: a
// library of another one can write a number or an error in another way.
//
// Every answer comes from the operations of port/oracle/ops, which call the
// functions of the server. A file holds the questions in a fixed order, and the
// ones that are drawn come from a fixed seed, so the same code gives the same
// bytes, on every machine.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

const (
	// maxFile lets GitHub show the differences of a file, which it does not for a larger one.
	maxFile = 1_000_000
	// maxAll is a tenth of it for each of the subjects, and as much again for the few that
	// need more. Whoever clones the repository gets the files, compressed to a tenth, and every
	// change of an answer adds to its history. More cases than that belong into a comparison
	// with the oracle, which stores none.
	maxAll = 8_000_000
)

func main() {
	ops.Quiet()
	check := flag.Bool("check", false, "write nothing, and fail when a file differs from what the code gives")
	dir := flag.String("dir", filepath.Join("port", "vectors"), "the directory of the files")
	flag.Parse()
	err := checkToolchain(filepath.Join(*dir, "..", "..", ".go-version"))
	if err == nil {
		err = run(*dir, *check, subjects)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "vectors:", err)
		os.Exit(1)
	}
}

// checkToolchain refuses a Go that the server is not built with.
func checkToolchain(path string) error {
	// #nosec G304 -- a file of the repository.
	want, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("the version of Go: %w", err)
	}
	if want := "go" + strings.TrimSpace(string(want)); runtime.Version() != want {
		return fmt.Errorf("this is %s, and the server is built with %s: set GOTOOLCHAIN=%s", runtime.Version(), want, want)
	}
	return nil
}

// run writes or checks the files of some subjects, which are all that dir may hold.
func run(dir string, check bool, some []subject) error {
	var problems []error
	known, total := map[string]bool{}, 0
	for _, s := range some {
		content, cases, err := s.render()
		if err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		total += len(content)
		if len(content) >= maxFile {
			return fmt.Errorf("%s: %d bytes, and a file stays below %d", s.name, len(content), maxFile)
		}
		path := filepath.Join(dir, s.name+".json")
		known[path] = true
		if check {
			problems = append(problems, compare(path, content))
			continue
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			return err
		}
		fmt.Printf("%-24s %5d cases %7d bytes\n", s.name, cases, len(content))
	}
	if total >= maxAll {
		return fmt.Errorf("the files have %d bytes, and stay below %d", total, maxAll)
	}
	return errors.Join(append(problems, strays(dir, known))...)
}

// compare reports the first line in which a file differs from content.
func compare(path string, content []byte) error {
	// #nosec G304 -- a file of the repository.
	stored, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if bytes.Equal(stored, content) {
		return nil
	}
	have, want := bytes.Split(stored, []byte("\n")), bytes.Split(content, []byte("\n"))
	line := 0
	for line < min(len(have), len(want)) && bytes.Equal(have[line], want[line]) {
		line++
	}
	return fmt.Errorf("%s:%d is not what the code gives:\n  file %s\n  code %s", path, line+1, excerpt(have, line), excerpt(want, line))
}

func excerpt(lines [][]byte, line int) []byte {
	const enough = 400
	if line >= len(lines) {
		return []byte("(the end)")
	}
	return lines[line][:min(len(lines[line]), enough)]
}

// strays reports the files that no subject has.
func strays(dir string, known map[string]bool) error {
	found, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return err
	}
	var problems []error
	for _, path := range found {
		if !known[path] {
			problems = append(problems, fmt.Errorf("%s belongs to no subject", path))
		}
	}
	return errors.Join(problems...)
}
