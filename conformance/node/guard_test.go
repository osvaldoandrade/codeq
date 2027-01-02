package node

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// anotherProcess names the variable that makes TestInAnotherProcess do something.
const anotherProcess = "CODEQ_CONFORMANCE_ANOTHER_PROCESS"

// What the other process does.
const (
	waits   = "waits"    // starts a server and waits for its own end
	panics  = "panics"   // starts a server and panics
	looksUp = "looks up" // looks a program up, and passes
	passes  = "passes"   // passes
)

// other returns a test process that does one thing and has not begun.
func other(t *testing.T, does string, flags ...string) *exec.Cmd {
	t.Helper()
	process := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestInAnotherProcess$", "-test.v"}, flags...)...)
	process.Env = append(os.Environ(), anotherProcess+"="+does, BinaryVariable+"="+Binary(t))
	process.Dir = t.TempDir()
	return process
}

// TestInAnotherProcess is for the tests below, which run it as a process that can die.
func TestInAnotherProcess(t *testing.T) {
	does := os.Getenv(anotherProcess)
	switch does {
	case "":
		t.Skip("there is nothing to do in this process")
	case looksUp:
		Binary(t)
	case waits, panics:
		n := Start(t)
		left, err := newGuard(removeRest, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("server %d\ndirectory %s\n", n.process.Process.Pid, left.shell.Args[3])
		if does == panics {
			go panic("a test that panics runs no cleanup")
		}
		<-t.Context().Done()
	}
}

// runs reports whether there is a process with an ID.
func runs(id int) bool { return !errors.Is(syscall.Kill(id, 0), syscall.ESRCH) }

func TestNoServerOutlivesItsTest(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*os.Process) error{
		"the test panics":     nil,
		"the test is killed":  (*os.Process).Kill,
		"its time is over":    func(p *os.Process) error { return p.Signal(syscall.SIGQUIT) }, // from go test
		"somebody interrupts": func(p *os.Process) error { return p.Signal(syscall.SIGINT) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			does := waits
			if end == nil {
				does = panics
			}
			process := other(t, does)
			output, err := process.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := process.Start(); err != nil {
				t.Fatal(err)
			}
			var id int
			var directory string
			for lines := bufio.NewScanner(output); directory == "" && lines.Scan(); {
				if said, ok := strings.CutPrefix(lines.Text(), "server "); ok {
					id, _ = strconv.Atoi(said)
				}
				directory, _ = strings.CutPrefix(lines.Text(), "directory ")
				if directory == lines.Text() {
					directory = ""
				}
			}
			if id == 0 || directory == "" {
				t.Fatalf("the other process says nothing of a server: %v", process.Wait())
			}
			if end != nil {
				if !runs(id) {
					t.Error("the server has ended before its test")
				}
				if err := end(process.Process); err != nil {
					t.Fatal(err)
				}
			}
			_, _ = io.Copy(io.Discard, output)
			if err := process.Wait(); err == nil {
				t.Error("the other process has passed")
			}
			wait.Until(t, wait.DefaultTimeout, "the server to end with its test", func() bool { return !runs(id) })
			wait.Until(t, wait.DefaultTimeout, "the directory to be removed", func() bool {
				_, err := os.Stat(directory)
				return errors.Is(err, os.ErrNotExist)
			})
		})
	}
}

// A guard that was released leaves the process alone, whoever has its ID by then.
func TestAReleasedGuardKillsNobody(t *testing.T) {
	t.Parallel()
	process := exec.CommandContext(t.Context(), "/bin/sh", "-c", "read -r line")
	hold, err := process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	Guard(t, process)()
	if _, err := io.WriteString(hold, "\n"); err != nil {
		t.Fatal(err)
	}
	if err := process.Wait(); err != nil {
		t.Errorf("the process ends with %v", err)
	}
}

// go test keeps the result of a test process that leaves it a list of what the tests have
// read. A program is not on it, so a result that depends on one must not be kept.
func TestTheResultOfAProgramIsNotKept(t *testing.T) {
	t.Parallel()
	if flag.Lookup(inputsFlag) == nil {
		t.Fatalf("go test has no flag -%s any more; find out how it says now that it keeps a result", inputsFlag)
	}
	for does, kept := range map[string]bool{passes: true, looksUp: false} {
		inputs := filepath.Join(t.TempDir(), "testlog.txt")
		if out, err := other(t, does, "-"+inputsFlag+"="+inputs).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", does, err, out)
		}
		if _, err := os.Stat(inputs); (err == nil) != kept {
			t.Errorf("a process that %s: %v; want its inputs to be there: %t", does, err, kept)
		}
	}
}

// failures is a test that fails without the real one. What it has to clean up, the real one does.
type failures struct {
	testing.TB
	said []string
}

func (f *failures) Errorf(format string, about ...any) {
	f.said = append(f.said, fmt.Sprintf(format, about...))
}
func (f *failures) Failed() bool { return len(f.said) > 0 }

func TestAServerThatEndsByItselfFailsItsTest(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		then  func(n *Node)
		fails bool
	}{
		"nobody notices":               {func(*Node) {}, true},
		"it is stopped too late":       {(*Node).Stop, true},
		"it is halted too late":        {(*Node).Halt, true},
		"it is killed too late":        {(*Node).Kill, true},
		"it is started again":          {(*Node).Start, true},
		"somebody has waited for it":   {func(n *Node) { n.Wait() }, false},
		"somebody waits and starts it": {func(n *Node) { n.Wait(); n.Start() }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test := &failures{TB: t}
			n := Start(test)
			if err := n.process.Process.Kill(); err != nil { // behind the back of n
				t.Fatal(err)
			}
			<-n.ended
			tc.then(n)
			End(n)
			if said := strings.Join(test.said, "\n"); (said != "") != tc.fails || tc.fails && !strings.Contains(said, "has ended with -1") {
				t.Errorf("the test says %q, want it to fail: %t", said, tc.fails)
			}
		})
	}
}

// Whoever asks a server that takes connections and never answers gets an error.
func TestNobodyWaitsForEver(t *testing.T) {
	t.Parallel()
	silent, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", loopback+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	n := New(t)
	n.Address = silent.Addr().String()
	began := time.Now()
	if n.Ready() {
		t.Error("a server that says nothing is ready")
	}
	if took := time.Since(began); took > 2*lookTimeout {
		t.Errorf("the question took %s, want %s at most", took, lookTimeout)
	}
}

// go test runs the tests of a package in its directory, and nobody who names a program has
// that in mind.
func TestAProgramIsNamedFromTheRootOfTheRepository(t *testing.T) {
	t.Setenv(BinaryVariable, filepath.Join("conformance", "node", "node.go"))
	path, err := (&program{variable: BinaryVariable}).find()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("node.go"); err != nil || !filepath.IsAbs(path) {
		t.Fatalf("the program is at %q, %v", path, err)
	}
	here, _ := os.Stat("node.go")
	if found, err := os.Stat(path); err != nil || !os.SameFile(here, found) {
		t.Errorf("the program is at %s: %v", path, err)
	}
	t.Setenv(BinaryVariable, "no/such/server")
	if path, err := (&program{variable: BinaryVariable}).find(); err == nil || !strings.Contains(err.Error(), BinaryVariable) {
		t.Errorf("a program that is not there is at %s: %v", path, err)
	}
}
