//go:build unix

package cli

import (
	"bytes"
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
	// Closing a terminal can throw away what nobody has read yet: macOS does so when a signal
	// comes in between. So the test reads up to a mark of its own, and closes it after that.
	const end = "\x00nothing comes after this\x00"
	said := make(chan string)
	go func() {
		var all []byte
		for some := make([]byte, 4096); !bytes.HasSuffix(all, []byte(end)); {
			n, err := screen.Read(some)
			all = append(all, some[:n]...)
			if err != nil {
				t.Errorf("the terminal: %v", err)
				break
			}
		}
		said <- strings.TrimSuffix(string(all), end)
	}()
	if _, err := io.WriteString(screen, lines); err != nil {
		t.Error(err)
	}
	_ = command.Wait() // its state says how it has ended
	release()
	if _, err := io.WriteString(terminal, end); err != nil {
		t.Error(err)
		_ = terminal.Close() // so that the reader ends
	}
	all := <-said
	_ = terminal.Close()
	return all
}
