// Package process checks a server as the one who runs it sees it: its command line, its
// configuration, its signals, its log and its exit code, and the files that ship with it.
package process

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

func TestMain(m *testing.M) { node.Main(m) }

const (
	// The tokens of the static providers that the tests configure.
	producerToken = "producer-token"
	workerToken   = "worker-token"

	producerAuthConfig = `{"token":"producer-token","subject":"producer","raw":{"tenantId":"acme"}}`
	workerAuthConfig   = `{"token":"worker-token","subject":"worker","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"acme"}}`

	// runTimeout bounds every wait for a server to listen or to end.
	runTimeout = 30 * time.Second

	task  = `{"command":"RENDER","payload":{"n":1},"priority":5}`
	claim = `{"commands":["RENDER"],"leaseSeconds":30,"waitSeconds":0}`
)

// client keeps its connections open between requests: a test polls and calls many times, and
// one connection per request would use up local ports on a machine that runs many suites.
var client = &http.Client{
	Timeout:   suite.Patience,
	Transport: &http.Transport{MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second},
}

// running is a server that answers, or has.
type running struct{ *node.Node }

// basic has the static provider for producers and workers, and a store that does not exist.
func basic(t *testing.T) *node.Settings {
	t.Helper()
	settings := node.Basic(filepath.Join(t.TempDir(), "pebble"))
	settings.ProducerAuthConfig = json.RawMessage(producerAuthConfig)
	settings.WorkerAuthConfig = json.RawMessage(workerAuthConfig)
	return settings
}

// singleVoter is basic for a Raft cluster of one node.
func singleVoter(t *testing.T) *node.Settings {
	t.Helper()
	settings := basic(t)
	address := node.Addresses(t, 1)[0]
	settings.Raft = node.RaftSettings{
		Enabled: true, SelfID: "node-1", BindAddr: address, Bootstrap: true, Peers: map[string]string{"node-1": address},
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	return settings
}

// prepare returns a server with these settings that does not run yet.
func prepare(t *testing.T, settings *node.Settings) *running {
	t.Helper()
	n := node.Configured(t, settings)
	n.Token = producerToken
	return &running{n}
}

// start runs a server with these settings, which must come up.
func start(t *testing.T, settings *node.Settings) *running {
	t.Helper()
	r := prepare(t, settings)
	r.begin(t)
	return r
}

func (r *running) begin(t *testing.T) {
	t.Helper()
	if err := r.Begin(); err != nil {
		t.Fatal(err)
	}
}

// refused returns the errors of a server with these settings. It must end by itself: these
// settings never get as far as serving.
func refused(t *testing.T, settings *node.Settings) string {
	t.Helper()
	r := prepare(t, settings)
	if err := r.Begin(); err == nil {
		t.Fatalf("the server serves at %s, want an error", r.Address)
	}
	if status := r.Wait(); status != 1 {
		t.Fatalf("the server ends with %d, want 1\n%s", status, r.Log())
	}
	return r.Errors()
}

// run runs a server with arguments to its end. What it returns begins after the line in which
// every command says which build it is.
func run(t *testing.T, env map[string]string, args ...string) (stdout, stderr string, status int) {
	t.Helper()
	stdout, stderr, status = node.Run(t, env, args...)
	return stdout, build.ReplaceAllString(stderr, ""), status
}

var build = regexp.MustCompile(`\A\[INFO\] codeq-server .*\n`)

// withFile returns a server that does not run yet, whose configuration file is body. env is
// the rest of its environment.
func withFile(t *testing.T, body string, env map[string]string) *running {
	t.Helper()
	variables := map[string]string{"CODEQ_CONFIG_PATH": writeFile(t, body)}
	for name, value := range env {
		variables[name] = value
	}
	return withEnvironment(t, variables)
}

// withEnvironment returns a server that does not run yet and has this environment, and its
// port in it.
func withEnvironment(t *testing.T, env map[string]string) *running {
	t.Helper()
	n := node.New(t)
	_, port, err := net.SplitHostPort(n.Address)
	if err != nil {
		t.Fatal(err)
	}
	n.Token = producerToken
	n.Env = map[string]string{"PORT": port}
	for name, value := range env {
		n.Env[name] = value
	}
	return &running{n}
}

// writeFile writes a configuration file and returns its path.
func writeFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codeq.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// settings reads the YAML that --validate prints.
func settings(t *testing.T, output string) map[string]any {
	t.Helper()
	var s map[string]any
	if err := yaml.Unmarshal([]byte(output), &s); err != nil {
		t.Fatalf("the output is not YAML: %v\n%s", err, output)
	}
	return s
}

// lines returns what the server has written to its standard output so far, without a last line
// that it is still writing.
func (r *running) lines() []string {
	output := r.Output()
	return strings.Split(strings.TrimSuffix(output[:strings.LastIndexByte(output, '\n')+1], "\n"), "\n")
}

// call sends one request to the server and returns the status and the body.
func (r *running) call(t *testing.T, method, path, token, body string) (int, string) {
	t.Helper()
	status, answer, err := tryCall(method, r.URL()+path, token, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, answer
}

// tryCall sends one request and returns the status and the body, or the error of a request
// that got no answer.
func tryCall(method, url, token, body string) (int, string, error) {
	//nolint:noctx // the client has a timeout
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), err
}

// createTask creates a task as the producer holding token and returns its ID.
func (r *running) createTask(t *testing.T, token string) string {
	t.Helper()
	status, body := r.call(t, http.MethodPost, "/v1/codeq/tasks", token, task)
	if status != http.StatusAccepted {
		t.Fatalf("create task: status %d, body %s", status, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.ID == "" {
		t.Fatalf("create task: no id in %s (%v)", body, err)
	}
	return created.ID
}

// claimAnswer is how a claim sent in the background ended.
type claimAnswer struct {
	status int
	err    error
}

// claimInBackground sends a claim that waits for a task, and returns the channel that receives
// its outcome once the claim has reached the server and waits there. It calls the server
// itself, whose connections close with it.
func (r *running) claimInBackground(t *testing.T, waitSeconds int) <-chan claimAnswer {
	t.Helper()
	const attempts = "codeq_claim_attempts_total"
	before := r.Metrics(attempts).Total(attempts, nil)
	answered := make(chan claimAnswer, 1)
	go func() {
		body := fmt.Sprintf(`{"commands":["RENDER"],"leaseSeconds":30,"waitSeconds":%d}`, waitSeconds)
		status, _, err := tryCall(http.MethodPost, "http://"+r.Address+"/v1/codeq/tasks/claim", workerToken, body)
		answered <- claimAnswer{status: status, err: err}
	}()
	wait.Until(t, runTimeout, "the claim to reach the server", func() bool { return r.Metrics(attempts).Total(attempts, nil) > before })
	return answered
}

// stuckRequest sends a claim whose body never ends, and returns the channel that receives its
// outcome. The handler of such a request returns when its connection closes. An http.Client
// would not notice that: it waits for its own body first. The server asks for the body with
// "100 Continue" when it begins to read it, and so the request is in flight then.
func (r *running) stuckRequest(t *testing.T) <-chan claimAnswer {
	t.Helper()
	conn, err := net.Dial("tcp", r.Address) //nolint:noctx // it is on this machine
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST /v1/codeq/tasks/claim HTTP/1.1\r\nHost: codeq\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: 1000\r\nExpect: 100-continue\r\n\r\n", workerToken)
	if err != nil {
		t.Fatal(err)
	}
	answers := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(runTimeout))
	if line, err := answers.ReadString('\n'); err != nil || !strings.HasPrefix(line, "HTTP/1.1 100 ") {
		t.Fatalf("the server does not ask for the body: %q, %v", line, err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	if _, err := io.WriteString(conn, "{"); err != nil {
		t.Fatal(err)
	}
	answered := make(chan claimAnswer, 1)
	go func() {
		if _, err := answers.ReadString('\n'); err != nil { // the end of the interim answer
			answered <- claimAnswer{err: err}
			return
		}
		resp, err := http.ReadResponse(answers, nil)
		if err != nil {
			answered <- claimAnswer{err: err}
			return
		}
		_ = resp.Body.Close()
		answered <- claimAnswer{status: resp.StatusCode}
	}()
	return answered
}

// expectCut fails unless the server has closed the connection of a request without an answer.
func expectCut(t *testing.T, answered <-chan claimAnswer) {
	t.Helper()
	select {
	case got := <-answered:
		if got.err == nil {
			t.Fatalf("a request that does not end has the status %d, want a closed connection", got.status)
		}
	case <-time.After(runTimeout):
		t.Fatal("a request that does not end was never cut")
	}
}

// refusesConnections reports whether nothing accepts on addr any more.
func refusesConnections(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond) //nolint:noctx // it has a timeout
	if err != nil {
		return true
	}
	_ = conn.Close()
	return false
}

// expectNotOpened fails if there is anything at the path of a data directory.
func expectNotOpened(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the data directory was opened before the configuration was refused (stat: %v)", err)
	}
}
