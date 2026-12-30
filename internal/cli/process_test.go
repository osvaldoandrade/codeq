package cli

import (
	"bytes"
	"os"
	"os/signal"
	"strings"
	"sync"
	"testing"

	"github.com/fatih/color"
)

func TestMain(m *testing.M) {
	color.NoColor = true // also when somebody runs the tests at a terminal
	// The first use of os/signal starts a goroutine that never ends. In a bubble of a test
	// it would keep that from ending.
	first := make(chan os.Signal, 1)
	signal.Notify(first, os.Interrupt)
	signal.Stop(first)
	os.Exit(m.Run())
}

// ended is what a script sees of a command that has run: the exit status and the two
// streams.
type ended struct {
	status         int
	stdout, stderr string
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
