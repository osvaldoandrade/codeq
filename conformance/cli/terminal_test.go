//go:build unix

package cli

import (
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/term"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

// typeAt runs a command at a terminal where somebody types lines and reads the standard
// error. It returns what was there to read.
func typeAt(t *testing.T, command *exec.Cmd, lines string) string {
	t.Helper()
	screen, name, err := openTerminal()
	if err != nil {
		t.Fatal(err)
	}
	defer screen.Close()
	terminal, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The test wants to read what the command writes, without an echo and as it is.
	if _, err := term.MakeRaw(int(terminal.Fd())); err != nil {
		t.Fatal(err)
	}
	command.Stdin, command.Stderr = terminal, terminal
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	release := node.Guard(t, command)
	said := make(chan string)
	go func() {
		var all strings.Builder
		_, _ = io.Copy(&all, screen) // it ends with an error once nobody has the terminal
		said <- all.String()
	}()
	if _, err := io.WriteString(screen, lines); err != nil {
		t.Error(err)
	}
	_ = command.Wait() // its state says how it has ended
	release()
	_ = terminal.Close()
	return <-said
}
