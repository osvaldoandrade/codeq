package cli

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fatih/color"
)

// asProcess is the variable that makes this test binary the command line itself.
const asProcess = "CODEQ_TEST_IS_THE_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(asProcess) != "" {
		Execute()
		os.Exit(0)
	}
	color.NoColor = true // also when somebody runs the tests at a terminal
	// The first use of os/signal starts a goroutine that never ends. In a bubble of a test
	// it would keep that from ending.
	first := make(chan os.Signal, 1)
	signal.Notify(first, os.Interrupt)
	signal.Stop(first)
	os.Exit(m.Run())
}

// process is a run of the command line as a program of its own, with the exit status and
// the two streams that a script sees.
type process struct {
	// binary is another codeq than the one of this package.
	binary string
	dir    string
	env    []string
	stdin  string
	args   []string
	// until is a text on the standard output after which the program is interrupted.
	until string
}

type ended struct {
	status         int
	stdout, stderr string
}

func (p process) run(t *testing.T) ended {
	t.Helper()
	if p.binary == "" {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		// Under -cover the binary writes its counters when it ends, and would warn on the
		// standard error without a place for them.
		p.binary, p.env = self, append(p.env, asProcess+"=1", "GOCOVERDIR="+t.TempDir())
	}
	cmd := exec.CommandContext(t.Context(), p.binary, p.args...)
	// Nothing of the user's own environment reaches it, such as CODEQ_PRODUCER_TOKEN.
	cmd.Dir, cmd.Env = p.dir, append([]string{"HOME=" + p.dir, "CODEQ_CONFIG_DIR=" + p.dir}, p.env...)
	cmd.Stdin = strings.NewReader(p.stdin)
	stdout, stderr := &watched{text: p.until, seen: make(chan struct{})}, &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if p.until != "" {
		select {
		case <-stdout.seen:
		case <-time.After(20 * time.Second):
			t.Errorf("codeq %v did not print %q", p.args, p.until)
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Errorf("codeq %v: %v", p.args, err)
		}
	}
	err := cmd.Wait()
	var failed *exec.ExitError
	if err != nil && !errors.As(err, &failed) {
		t.Fatal(err)
	}
	return ended{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

// watched is an output that says when it has a text.
type watched struct {
	text string
	seen chan struct{}

	mu   sync.Mutex
	all  bytes.Buffer
	told bool
}

func (w *watched) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.all.Write(p)
	if !w.told && strings.Contains(w.all.String(), w.text) {
		w.told = true
		close(w.seen)
	}
	return n, err
}

func (w *watched) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.all.String()
}
