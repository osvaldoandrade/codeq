package differential

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// ReferenceVariable names the environment variable with the path of the server that is
// right by definition. Without it, it is the one of this repository. The server under test
// is that of node.BinaryVariable.
const ReferenceVariable = "CODEQ_REFERENCE_BIN"

// side is one of the two servers.
type side int

const (
	judge     side = iota // the reference
	candidate             // the server under test
)

var sides = [...]side{judge, candidate}

func (s side) String() string { return [...]string{"reference", "under test"}[s] }

var builtReference = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "reference-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "codeq-server")
	// #nosec G204 -- path is a new directory and a fixed name.
	build := exec.CommandContext(context.Background(), "go", "build", "-o", path, "./cmd/server")
	build.Dir = shipped.Path()
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the reference: %w\n%s", err, out)
	}
	return path, nil
})

// binaries returns the paths of the reference and of the server under test.
func binaries(tb testing.TB) [2]string {
	tb.Helper()
	tested := node.Binary(tb)
	if path := os.Getenv(ReferenceVariable); path != "" {
		return [2]string{fromRoot(path), tested}
	}
	if os.Getenv(node.BinaryVariable) == "" {
		return [2]string{tested, tested} // it has just been built from this repository
	}
	path, err := builtReference()
	if err != nil {
		tb.Fatal(err)
	}
	return [2]string{path, tested}
}

// hasEnded is the class of the difference that only the server under test has ended.
const hasEnded = "the server has ended"

// startTime is how long a server may take to start, and to end. It is a minute because other
// work may keep the machine busy, and not because a server needs that.
const startTime = time.Minute

// server is a process. Package node chooses its addresses and what every server of the tests
// is told, but it runs one binary for all of them, and here there are two. And it fails the
// test where a server does not do what it is asked, which here can be the difference that the
// test is looking for. So the process is started and ended here.
type server struct {
	tb      testing.TB
	side    side
	binary  string
	node    *node.Node
	process *exec.Cmd
	ended   chan struct{} // closed when the process has ended, and nil when none should run
	told    bool          // a difference says that the process has ended
	log     *output
	client  *http.Client
}

func newServer(tb testing.TB, s side, binary string, profile *Profile, env map[string]string) *server {
	tb.Helper()
	// A long run has a thousand pairs, and a directory of the testing package would stay until
	// the last one is done. See remove.
	data, err := os.MkdirTemp("", "data-") //nolint:usetesting // it has to go before the test ends
	if err != nil {
		tb.Fatal(err)
	}
	n := node.New(tb, func(own map[string]string) {
		maps.Copy(own, env)
		own["PERSISTENCE_CONFIG"] = fmt.Sprintf(`{"path":%q,"fsyncOnCommit":%t,"numShards":%d}`, data, profile.durable, max(profile.shards, 1))
	})
	n.Data = data
	return &server{tb: tb, side: s, binary: binary, node: n, client: &http.Client{
		Timeout:   time.Minute,
		Transport: &http.Transport{MaxIdleConnsPerHost: 64, DisableCompression: true},
		// A redirect is an answer like any other.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// launch starts the process, also once more after stop: it has the same data then.
func (s *server) launch() error {
	s.log, s.told = &output{}, false
	s.process = node.Command(s.tb, s.node.Env)
	s.process.Path, s.process.Args[0] = s.binary, s.binary
	s.process.Stdout, s.process.Stderr = s.log, s.log
	if err := s.process.Start(); err != nil {
		return fmt.Errorf("start the server %v: %w", s.side, err)
	}
	release := node.Guard(s.tb, s.process) // no server outlives the test
	process, ended := s.process, make(chan struct{})
	s.ended = ended
	go func() {
		_ = process.Wait() // its state says how it has ended
		release()
		close(ended)
	}()
	return nil
}

// ready waits until the server answers.
func (s *server) ready() error {
	for until := time.Now().Add(startTime); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
		if s.down() {
			return fmt.Errorf("the server %v has ended: %v\n%s", s.side, s.process.ProcessState, s.log)
		}
		answer, err := s.client.Get("http://" + s.node.Address + "/readyz")
		if err != nil {
			continue
		}
		if err := answer.Body.Close(); err == nil && answer.StatusCode == http.StatusOK {
			return nil
		}
	}
	return fmt.Errorf("the server %v is not ready after %s\n%s", s.side, startTime, s.log)
}

// down reports whether the process has ended.
func (s *server) down() bool {
	select {
	case <-s.ended:
		return true
	default:
		return false
	}
}

// ends reports whether the process ends now. A connection breaks a moment before the
// process is gone.
func (s *server) ends() bool {
	select {
	case <-s.ended:
		return true
	case <-time.After(time.Second):
		return false
	}
}

// stop asks the process to end, and waits until it has. A process that has ended before is a
// mistake, unless a difference has said so already: nobody has asked it to.
func (s *server) stop() error {
	s.client.CloseIdleConnections()
	if s.ended == nil {
		return nil
	}
	process := s.process
	if s.down() {
		s.ended = nil
		if s.told {
			return nil
		}
		return fmt.Errorf("the server %v has ended by itself: %v\n%s", s.side, process.ProcessState, s.log)
	}
	if err := s.process.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	select {
	case <-s.ended:
	case <-time.After(startTime):
		_ = s.process.Process.Kill()
		<-s.ended
		return fmt.Errorf("the server %v did not end", s.side)
	}
	s.ended = nil
	if status := process.ProcessState.ExitCode(); status != 0 {
		return fmt.Errorf("the server %v ended with %d\n%s", s.side, status, s.log)
	}
	return nil
}

// remove removes the data of a server that has ended.
func (s *server) remove() error { return os.RemoveAll(s.node.Data) }

// output keeps what a process writes.
type output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}
