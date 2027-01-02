package node

import (
	"context"
	"io"
	"os/exec"
	"strconv"
	"testing"
)

// A test process that panics runs no cleanup, and one that is killed runs nothing at all. What
// has to end with it is left to a shell that reads from a pipe which only the test process
// holds. The pipe closes when that process is gone, however it went.
//
// The shell ignores the signals that a terminal sends to a whole group of processes: it is there
// for what is left after them.
const (
	// killRest kills a process, unless it is told before that the process has ended.
	killRest = `trap '' HUP INT QUIT TERM; read -r ended || kill -9 "$0"`
	// removeRest removes a directory.
	removeRest = `trap '' HUP INT QUIT TERM; read -r ended; rm -rf "$0"`
)

// guard is such a shell. Whoever has started it keeps it: a pipe that nobody knows any more is
// closed.
type guard struct {
	shell *exec.Cmd
	pipe  io.WriteCloser
}

func newGuard(script, what string) (*guard, error) {
	// #nosec G204 -- the script is one of two constants, and what is the ID of a process or a directory that this package has made.
	shell := exec.CommandContext(context.Background(), "/bin/sh", "-c", script, what)
	pipe, err := shell.StdinPipe()
	if err != nil {
		return nil, err
	}
	return &guard{shell: shell, pipe: pipe}, shell.Start()
}

// release tells the shell that it is over, and waits until the shell has ended.
func (g *guard) release() {
	_, _ = io.WriteString(g.pipe, "\n")
	_ = g.shell.Wait() // it closes the pipe
}

// Guard kills a process that runs when the process of the test ends before release is called.
// Call release as soon as the process has been waited for, because its ID can go to another
// one from then on.
func Guard(tb testing.TB, process *exec.Cmd) (release func()) {
	tb.Helper()
	g, err := newGuard(killRest, strconv.Itoa(process.Process.Pid))
	if err != nil {
		_ = process.Process.Kill()
		tb.Fatalf("nobody would end %s: %v", process.Path, err)
	}
	return g.release
}
