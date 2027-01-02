// Package node runs a codeQ server as a process of its own, so that the same test can run
// against the server in Go and against the one in Rust (ADR 0032).
//
// CODEQ_SERVER_BIN is the server to test. Without it the one of this repository is built.
package node

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	static = "static" // the provider of one token

	// Token is the one token that the server knows. It is that of a producer who may do
	// everything, and that of a worker.
	Token = "dev-token"
	// Tenant is the tenant of both.
	Tenant = "dev-tenant"
	// BinaryVariable names the environment variable with the path of the server.
	// A relative one begins at the root of the repository.
	BinaryVariable = "CODEQ_SERVER_BIN"
	// CommandLineVariable names the one with the path of the command line.
	CommandLineVariable = "CODEQ_CLI_BIN"

	// stopTimeout is longer than a server takes to drain by default.
	stopTimeout = time.Minute
	// RequestTimeout is for a request of a test. It is longer than any that waits on purpose, and
	// there for a server that takes a connection and never answers.
	RequestTimeout = 2 * time.Minute
	// commandTimeout is for a server that does one thing and ends.
	commandTimeout = time.Minute

	// inputsFlag has go test give a test process a file for the list of what the tests have
	// read, when it is going to keep the result.
	inputsFlag = "test.testlogfile"

	// lookTimeout is for a question that a server answers from its memory.
	lookTimeout = 5 * time.Second
	// startTimeout is for a server that opens its stores and asks the others of its cluster. Each
	// shard syncs the disk several times for that, which takes long on a machine that is busy.
	startTimeout = time.Minute
	// loopback is where the servers of a test listen.
	loopback = "127.0.0.1"
)

// Node is a server that runs as a process.
type Node struct {
	// Settings become its configuration file, if there are any. Env is the environment of
	// the process, and nothing else is in it. Change them while the server is down.
	Settings *Settings
	Env      map[string]string
	// Data is its data directory.
	Data string
	// Address is that of its HTTP API, Worker and Producer are those of its streams.
	Address, Worker, Producer string
	// Token is what the test asks for the state of the node with, and Client how, if that
	// takes a certificate.
	Token  string
	Client *http.Client

	tb      testing.TB
	binary  string
	process *exec.Cmd
	ended   chan struct{}
	// log has both outputs, in the order in which they came.
	log, output, errors *log

	front  *front
	ending sync.Once
	// asked counts the SIGTERM signals that this process got.
	asked atomic.Int32
	// expected says that the end of this process is no surprise: it got a signal, or somebody
	// has waited for its end.
	expected atomic.Bool
}

// Binary returns the path of the server to test.
func Binary(tb testing.TB) string {
	tb.Helper()
	return server.path(tb)
}

// CommandLine returns the path of the command line to test.
func CommandLine(tb testing.TB) string {
	tb.Helper()
	return commandLine.path(tb)
}

var (
	server      = &program{variable: BinaryVariable, name: "codeq-server", source: "./cmd/server"}
	commandLine = &program{variable: CommandLineVariable, name: "codeq", source: "./cmd/codeq"}
)

// program is one that the tests run. The one of this repository is built when the
// environment names no other.
type program struct {
	variable, name, source string

	once sync.Once
	file string
	err  error
	// rest removes the directory of a program that was built, once the process of the tests is
	// gone: no single test knows that it is the last one.
	rest *guard
}

func (p *program) path(tb testing.TB) string {
	tb.Helper()
	forget()
	p.once.Do(func() { p.file, p.err = p.find() })
	if p.err != nil {
		tb.Fatal(p.err)
	}
	return p.file
}

func (p *program) find() (path string, err error) {
	if path := os.Getenv(p.variable); path != "" {
		if !filepath.IsAbs(path) {
			path = shipped.Path(path) // and not in the directory of a package, where go test runs its tests
		}
		// #nosec G703 -- it is the program that the one who runs the test has chosen.
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("%s: %w", p.variable, err)
		}
		return path, nil
	}
	dir, err := os.MkdirTemp("", "codeq-conformance-")
	if err != nil {
		return "", err
	}
	if p.rest, err = newGuard(removeRest, dir); err != nil {
		return "", errors.Join(err, os.RemoveAll(dir))
	}
	path = filepath.Join(dir, p.name)
	// #nosec G204 -- path is a new directory and a fixed name.
	build := exec.CommandContext(context.Background(), "go", "build", "-o", path, p.source)
	build.Dir = shipped.Path()
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build %s: %w\n%s", p.name, err, out)
	}
	return path, nil
}

// forget keeps go test from keeping the result of this process. It would show it again for
// another program, and for the same one after a change, because all it knows is what the tests
// read: it looks the list of that up in a file, and without the list there is nothing to keep.
func forget() {
	if inputs := flag.Lookup(inputsFlag); inputs != nil && inputs.Value.String() != "" {
		_ = os.Remove(inputs.Value.String())
	}
}

// Start runs a server without Raft until the end of the test, and returns when it is ready.
// The changes are made to its environment before that.
func Start(tb testing.TB, change ...func(env map[string]string)) *Node {
	tb.Helper()
	n := New(tb, change...)
	n.Start()
	return n
}

// New returns a server that is not running yet.
func New(tb testing.TB, change ...func(env map[string]string)) *Node {
	tb.Helper()
	n := newNode(tb, tb.TempDir())
	_, port, _ := net.SplitHostPort(n.Address)
	n.Env = map[string]string{
		"CODEQ_ENV":              "dev",
		"LOG_LEVEL":              "warn",
		"LOG_FORMAT":             "json",
		"BIND_ADDR":              loopback,
		"PORT":                   port,
		"WORKER_STREAM_ADDR":     n.Worker,
		"PRODUCER_STREAM_ADDR":   n.Producer,
		"PERSISTENCE_CONFIG":     fmt.Sprintf(`{"path":%q}`, n.Data),
		"PRODUCER_AUTH_PROVIDER": static,
		"PRODUCER_AUTH_CONFIG":   `{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`,
		"WORKER_AUTH_PROVIDER":   static,
		"WORKER_AUTH_CONFIG":     `{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`,
	}
	for _, apply := range change {
		apply(n.Env)
	}
	return n
}

// Configured returns a server that is not running yet and has these settings and no others.
// It gets a place for its HTTP API, and has streams only if the settings say so.
func Configured(tb testing.TB, settings *Settings) *Node {
	tb.Helper()
	var persistence struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(settings.PersistenceConfig, &persistence); err != nil {
		tb.Fatalf("persistenceConfig %s: %v", settings.PersistenceConfig, err)
	}
	n := newNode(tb, persistence.Path)
	n.Settings, n.Env = settings, map[string]string{}
	n.Worker, n.Producer = settings.WorkerStreamAddr, settings.ProducerStreamAddr
	return n
}

func newNode(tb testing.TB, data string) *Node {
	tb.Helper()
	addresses := Addresses(tb, 4)
	n := &Node{tb: tb, binary: Binary(tb), Data: data, Token: Token, Address: addresses[0], Worker: addresses[1], Producer: addresses[2]}
	n.front = newFront(n, addresses[3])
	tb.Cleanup(n.end)
	return n
}

// Addresses returns addresses where a server can listen, also one that starts later.
func Addresses(tb testing.TB, count int) []string {
	tb.Helper()
	free, err := ports.Free(count)
	if err != nil {
		tb.Fatal(err)
	}
	addresses := make([]string, count)
	for i, port := range free {
		addresses[i] = net.JoinHostPort(loopback, strconv.Itoa(port))
	}
	return addresses
}

// Start runs the server, also one that was stopped or killed: it has the same addresses and
// its data.
func (n *Node) Start() {
	n.tb.Helper()
	if err := n.Begin(); err != nil {
		n.tb.Fatal(err)
	}
	wait.Until(n.tb, wait.DefaultTimeout, "the server to be ready", func() bool {
		if !n.Running() {
			n.tb.Fatal(n.failure())
		}
		return n.Ready()
	})
}

// Begin runs the server and returns once its HTTP API answers, which is before a node of a
// cluster knows a leader. The error is an *EndedError when the server ends instead.
func (n *Node) Begin() error {
	n.tb.Helper()
	n.Launch()
	listens := wait.Poll(startTimeout, func() bool { return !n.Running() || n.look("/livez", nil) == nil })
	if !listens {
		// A server in Go writes what each of its goroutines does, and ends.
		n.tb.Fatalf("the server does not listen after %s, and ends with %d\n%s", startTimeout, n.Signal(syscall.SIGQUIT), n.log)
	}
	if !n.Running() {
		return n.failure()
	}
	n.front.open()
	return nil
}

// EndedError is a server that has ended although nobody had asked it to.
type EndedError struct {
	Status int
	Log    string
}

func (e *EndedError) Error() string {
	return fmt.Sprintf("the server has ended with %d\n%s", e.Status, e.Log)
}

func (n *Node) failure() error { return &EndedError{Status: n.Wait(), Log: n.Log()} }

// missed fails the test if the server has ended and nobody knows that yet.
func (n *Node) missed() {
	n.tb.Helper()
	if n.ended != nil && !n.Running() && !n.expected.Swap(true) {
		n.tb.Errorf("nobody had asked the server to end: %v", n.failure())
	}
}

// Launch runs the server and does not wait until it listens. If the server ends before somebody
// sends it a signal, the test has to Wait for that, or it fails.
func (n *Node) Launch() {
	n.tb.Helper()
	n.missed()
	env := map[string]string{}
	if n.Settings != nil {
		env["CODEQ_CONFIG_PATH"] = n.configure()
	}
	maps.Copy(env, n.Env)
	n.process = command(n.tb, n.binary, env)
	n.log, n.output, n.errors = &log{}, &log{}, &log{}
	n.process.Stdout, n.process.Stderr = io.MultiWriter(n.log, n.output), io.MultiWriter(n.log, n.errors)
	if err := n.process.Start(); err != nil {
		n.tb.Fatal(err)
	}
	release := Guard(n.tb, n.process)
	process, ended := n.process, make(chan struct{})
	n.ended = ended
	n.asked.Store(0)
	n.expected.Store(false)
	go func() {
		_ = process.Wait() // its state says how it has ended
		release()
		n.front.close()
		close(ended)
	}()
}

// Command returns the server to test with arguments, which has not begun. It finds env in its
// environment and nothing else, as it would in a container, and runs in an empty directory.
// Whoever starts it needs a Guard.
func Command(tb testing.TB, env map[string]string, args ...string) *exec.Cmd {
	tb.Helper()
	return command(tb, Binary(tb), env, args...)
}

func command(tb testing.TB, binary string, env map[string]string, args ...string) *exec.Cmd {
	tb.Helper()
	// #nosec G204 -- it is the server that the one who runs the test has chosen.
	process := exec.CommandContext(context.Background(), binary, args...)
	process.Dir = tb.TempDir()
	// A server that was built with -cover writes its counters there.
	process.Env = []string{"GOCOVERDIR=" + cmp.Or(os.Getenv("GOCOVERDIR"), tb.TempDir())}
	for name, value := range env {
		process.Env = append(process.Env, name+"="+value)
	}
	return process
}

// Run runs the server to test with arguments to its end, and returns what it has written and
// its exit code. See Command. One that goes on, such as a server that serves in place of only
// checking its settings, is killed after a time and fails the test.
func Run(tb testing.TB, env map[string]string, args ...string) (stdout, stderr string, status int) {
	tb.Helper()
	process := Command(tb, env, args...)
	var out, errs bytes.Buffer
	process.Stdout, process.Stderr = &out, &errs
	if err := process.Start(); err != nil {
		tb.Fatal(err)
	}
	release := Guard(tb, process)
	late := time.AfterFunc(commandTimeout, func() { _ = process.Process.Kill() })
	_ = process.Wait() // its state says how it has ended
	release()
	if !late.Stop() {
		tb.Errorf("the server with %q did not end within %s\n%s%s", args, commandTimeout, out.String(), errs.String())
	}
	return out.String(), errs.String(), process.ProcessState.ExitCode()
}

// configure writes the configuration file and returns its path.
func (n *Node) configure() string {
	n.tb.Helper()
	settings := *n.Settings
	host, port, _ := net.SplitHostPort(n.Address)
	if settings.Port == 0 {
		settings.Port, _ = strconv.Atoi(port)
	}
	settings.BindAddr = cmp.Or(settings.BindAddr, host)
	text, err := settings.YAML()
	if err != nil {
		n.tb.Fatal(err)
	}
	path := filepath.Join(n.tb.TempDir(), "codeq.yaml")
	if err := os.WriteFile(path, text, 0o600); err != nil {
		n.tb.Fatal(err)
	}
	return path
}

// Running reports whether the process runs.
func (n *Node) Running() bool {
	select {
	case <-n.ended:
		return false
	default:
		return n.ended != nil
	}
}

// Stop asks the server to end, and fails the test unless it does so without an error.
func (n *Node) Stop() {
	n.tb.Helper()
	if status := n.Signal(syscall.SIGTERM); status != 0 {
		n.tb.Errorf("the server ends with %d\n%s", status, n.log)
	}
}

// Kill ends the server at once.
func (n *Node) Kill() {
	n.tb.Helper()
	n.Signal(syscall.SIGKILL)
}

// Halt is Stop for a test that has nothing to do with how a node leaves. The second signal
// ends every wait: for load balancers, for workers, and for the node that takes over. On a busy
// machine the server may give up closing its stores as well, and say so with the code 1.
func (n *Node) Halt() {
	n.tb.Helper()
	if n.asked.Load() == 0 {
		n.Send(syscall.SIGTERM)
	}
	// Two signals at once are one to the process, and a third one would kill it.
	wait.Poll(time.Second, func() bool { return !n.Running() || n.draining() })
	if n.asked.Load() == 1 {
		n.Send(syscall.SIGTERM)
	}
	if status := n.Wait(); status != 0 && status != 1 {
		n.tb.Errorf("the server ends with %d after the second signal\n%s", status, n.log)
	}
}

// draining reports whether the node says that it stops. One that no longer answers does.
func (n *Node) draining() bool {
	err := n.look("/readyz", nil)
	return err != nil && (strings.Contains(err.Error(), `"status":"draining"`) || errors.Is(err, syscall.ECONNREFUSED))
}

// Signal sends a signal that ends the server, and returns its exit code: -1 after a kill.
func (n *Node) Signal(signal syscall.Signal) (status int) {
	n.tb.Helper()
	n.Send(signal)
	return n.Wait()
}

// Send sends a signal and does not wait for what the server makes of it. A server that has
// ended before its first signal fails the test.
func (n *Node) Send(signal syscall.Signal) {
	n.tb.Helper()
	n.missed()
	n.expected.Store(true)
	if signal == syscall.SIGTERM {
		n.asked.Add(1)
	}
	if err := n.process.Process.Signal(signal); err != nil && !errors.Is(err, os.ErrProcessDone) {
		n.tb.Fatal(err)
	}
}

// Wait waits until the server has ended, and returns its exit code. It is how a test says that
// the server ends by itself.
func (n *Node) Wait() (status int) {
	n.tb.Helper()
	n.expected.Store(true)
	select {
	case <-n.ended:
	case <-time.After(stopTimeout):
		_ = n.process.Process.Kill()
		<-n.ended
		n.tb.Errorf("the server did not end\n%s", n.log)
	}
	return n.process.ProcessState.ExitCode()
}

// end is the end of the test.
func (n *Node) end() {
	n.ending.Do(func() {
		n.missed()
		if n.Running() {
			n.Halt()
		}
		n.front.end()
		if n.tb.Failed() && n.log != nil {
			n.tb.Logf("the log of the server:\n%s", n.log)
		}
	})
}

// End ends several servers at once, as the end of the test does one by one.
func End(nodes ...*Node) {
	var all sync.WaitGroup
	for _, n := range nodes {
		all.Go(n.end)
	}
	all.Wait()
}

// Log returns what the server has written since it was started last.
func (n *Node) Log() string { return n.log.String() }

// Output returns the part of Log that the server has written to its standard output, and Errors
// the one that it has written to its standard error.
func (n *Node) Output() string { return n.output.String() }

// Errors is described at Output.
func (n *Node) Errors() string { return n.errors.String() }

// Call sends a request to the API and reads the answer into v, which can be nil. path begins
// after /v1/codeq.
func (n *Node) Call(method, path, body string, v any) (status int) {
	n.tb.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, n.URL()+"/v1/codeq"+path, strings.NewReader(body))
	if err != nil {
		n.tb.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		n.tb.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err == nil && v != nil {
		err = json.Unmarshal(answer, v)
	}
	if err != nil {
		n.tb.Fatalf("%s %s: %d %s: %v", method, path, resp.StatusCode, answer, err)
	}
	return resp.StatusCode
}

// log keeps what a process writes.
type log struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}
