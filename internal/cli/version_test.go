package cli

import (
	"bytes"
	"io"
	"runtime"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
)

// output runs the CLI with args and returns what it wrote to standard output.
func output(t *testing.T, args ...string) string {
	t.Helper()
	t.Setenv("CODEQ_CONFIG_DIR", t.TempDir())
	root, _ := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(io.Discard)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("codeq %v: %v", args, err)
	}
	return out.String()
}

func TestVersionCommandAndFlagPrintTheBuild(t *testing.T) {
	buildinfo.Stamp("1.2.3", "0123abc", "2026-12-25T10:00:00Z")
	t.Cleanup(func() { buildinfo.Stamp("", "", "") })

	want := "codeq version 1.2.3 (commit 0123abc, built 2026-12-25T10:00:00Z, " + runtime.Version() + ")\n"
	for _, args := range [][]string{{"version"}, {"--version"}} {
		if got := output(t, args...); got != want {
			t.Errorf("codeq %v printed %q, want %q", args, got, want)
		}
	}
}
