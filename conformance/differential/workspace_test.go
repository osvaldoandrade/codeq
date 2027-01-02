package differential

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	status, err := inOwnDirectory(m.Run)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		status = max(status, 1)
	}
	os.Exit(status)
}

func TestEverythingIsInTheDirectoryOfTheRun(t *testing.T) {
	t.Parallel()
	own := runPrefix + strconv.Itoa(os.Getpid())
	for name, dir := range map[string]string{"the testing package": t.TempDir(), "the servers": os.TempDir()} {
		if !strings.Contains(dir, own) {
			t.Errorf("%s has %s, which is not in %s", name, dir, own)
		}
	}
}

// A run that was killed leaves its directory. The next one removes it, and nothing else.
func TestTheDirectoriesOfDeadRunsAreRemoved(t *testing.T) {
	t.Parallel()
	dead := exec.CommandContext(t.Context(), "/bin/sh", "-c", ":")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	stays := map[string]bool{
		runPrefix + strconv.Itoa(dead.Process.Pid):  false,
		runPrefix + strconv.Itoa(os.Getpid()):       false, // another process had the number of this one
		runPrefix + strconv.Itoa(os.Getppid()):      true,
		runPrefix + "notes":                         true,
		runPrefix + "0":                             true,
		"another-" + strconv.Itoa(dead.Process.Pid): true,
	}
	for name := range stays {
		if err := os.MkdirAll(filepath.Join(parent, name, "data"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sweep(parent)
	for name, want := range stays {
		if _, err := os.Stat(filepath.Join(parent, name)); (err == nil) != want {
			t.Errorf("%s: it stays is %v, and should be %v", name, err == nil, want)
		}
	}
}

func TestARunMayNotFillTheDisk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 600), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := within(dir, 1200); err != nil {
		t.Error(err)
	}
	if err := within(dir, 1199); err == nil {
		t.Error("1,200 bytes are within 1,199")
	}
}
