package process

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

func TestRunServesUntilTheContextEndsAndClosesTheStores(t *testing.T) {
	t.Parallel()
	r := start(t, basic(t))
	if status, _ := r.call(t, http.MethodGet, "/metrics", "", ""); status != http.StatusOK {
		t.Fatalf("GET /metrics: status %d, want 200", status)
	}
	id := r.createTask(t, producerToken)
	r.Stop()
	if !refusesConnections(r.Address) {
		t.Errorf("%s still accepts connections after the server has ended", r.Address)
	}

	// The data directory is locked, so a second server on the same data only
	// starts if the first one closed its stores before it ended.
	r.begin(t)
	status, body := r.call(t, http.MethodGet, "/v1/codeq/tasks/"+id, producerToken, "")
	if status != http.StatusOK || !strings.Contains(body, id) {
		t.Fatalf("task %s after a restart: status %d, body %s", id, status, body)
	}
	r.Stop()
}

// The same with Raft: a voter serves, closes its log and its store in order when it ends, and
// opens them again.
func TestRunServesARaftVoterAndClosesIt(t *testing.T) {
	t.Parallel()
	r := prepare(t, singleVoter(t))
	leads := func() bool {
		status, _, err := tryCall(http.MethodGet, r.URL()+"/readyz/raft", "", "")
		return err == nil && status == http.StatusOK
	}

	r.begin(t)
	wait.Until(t, wait.DefaultTimeout, "the voter to lead its group", leads)
	id := r.createTask(t, producerToken)
	r.Stop()

	r.begin(t)
	wait.Until(t, wait.DefaultTimeout, "the restarted voter to lead its group", leads)
	if status, body := r.call(t, http.MethodGet, "/v1/codeq/tasks/"+id, producerToken, ""); status != http.StatusOK {
		t.Fatalf("task %s after a restart: status %d, body %s", id, status, body)
	}
	r.createTask(t, producerToken)
	r.Stop()
}

// expectNothingFound fails unless a claim that waited in a server that stops has found no task.
// A server that closed under the request would have cut the connection instead.
func expectNothingFound(t *testing.T, answered <-chan claimAnswer) {
	t.Helper()
	select {
	case got := <-answered:
		if got.err != nil || got.status != http.StatusNoContent {
			t.Fatalf("the claim in flight during the shutdown: status %d, err %v; want 204", got.status, got.err)
		}
	case <-time.After(runTimeout):
		t.Fatal("the claim in flight was never answered")
	}
}

func TestRunWaitsForTheRequestsInFlight(t *testing.T) {
	t.Parallel()
	r := start(t, basic(t))
	answered := r.claimInBackground(t, 5)
	select {
	case got := <-answered:
		// Only a machine stalled for all the seconds of the long poll gets
		// here; the test would then show nothing.
		t.Skipf("the claim ended (%+v) before the shutdown could start", got)
	default:
	}
	r.Stop()
	expectNothingFound(t, answered)
}

// A claim that waits for a task does not hold up a server that stops, however long it
// wants to wait.
func TestAWaitingClaimEndsWithTheServer(t *testing.T) {
	t.Parallel()
	r := start(t, basic(t))
	answered := r.claimInBackground(t, 30)
	began := time.Now()
	r.Stop()
	// The requests in flight have ten seconds, and this one is not to use them.
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the server took %s to stop", took)
	}
	expectNothingFound(t, answered)
}

// A request that does not end in time is not left running over stores that are about
// to close: its connection is closed, which cancels it.
func TestRunDropsTheRequestsThatOutlastTheGracePeriod(t *testing.T) {
	t.Parallel()
	settings := basic(t)
	// The stores get the last sixth of the grace period to close, after the requests
	// are cut off. Of one second that is too little on a machine that is busy.
	settings.Shutdown.GracePeriodSeconds = 3
	r := start(t, settings)
	answered := r.stuckRequest(t)
	r.Stop()
	expectCut(t, answered)
}

// A server is configured by the file that CODEQ_CONFIG_PATH names, overlaid by the environment
// and the defaults.
func TestRunLoadsTheConfigurationFromTheFileAndTheEnvironment(t *testing.T) {
	t.Parallel()
	persistence, err := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "pebble")})
	if err != nil {
		t.Fatal(err)
	}
	r := withFile(t, "", map[string]string{
		"PERSISTENCE_CONFIG":     string(persistence),
		"PRODUCER_AUTH_PROVIDER": "static",
		"PRODUCER_AUTH_CONFIG":   producerAuthConfig,
		"WORKER_AUTH_PROVIDER":   "static",
		"WORKER_AUTH_CONFIG":     workerAuthConfig,
		"STORAGE_RESERVE_BYTES":  "0",
		// What a shell sets to nothing is not set.
		"CODEQ_ENV": "", "LOG_LEVEL": "", "LOG_FORMAT": "", "BIND_ADDR": "", "PERSISTENCE_PROVIDER": "", "WORKER_STREAM_ADDR": "",
		"PRODUCER_STREAM_ADDR": "", "RAFT_ENABLED": "", "TRACING_ENABLED": "", "MEMORY_LIMIT_BYTES": "",
	})
	// The port comes from the file.
	r.Env["CODEQ_CONFIG_PATH"] = writeFile(t, "port: "+r.Env["PORT"]+"\nbindAddr: 127.0.0.1\nlogLevel: error\n")
	r.Env["PORT"] = ""
	r.begin(t)
	if others := taking(t, portOf(t, r.Address)); len(others) != 0 {
		t.Errorf("the server takes connections at %v, and the file says 127.0.0.1", others)
	}

	if status, _ := r.call(t, http.MethodGet, "/metrics", "", ""); status != http.StatusOK {
		t.Fatalf("GET /metrics: status %d, want 200", status)
	}
	// The provider and its token come from the environment: the token is
	// accepted (the task is unknown), another one is not.
	if status, body := r.call(t, http.MethodGet, "/v1/codeq/tasks/unknown", producerToken, ""); status != http.StatusNotFound {
		t.Errorf("read with the configured token: status %d, body %s; want 404", status, body)
	}
	if status, body := r.call(t, http.MethodGet, "/v1/codeq/tasks/unknown", "another-token", ""); status != http.StatusUnauthorized {
		t.Errorf("read with another token: status %d, body %s; want 401", status, body)
	}
	r.Stop()
}

// A configuration that cannot be loaded stops the start before anything is
// opened.
func TestRunRefusesAKeyThatIsNoSetting(t *testing.T) {
	t.Parallel()
	data := filepath.Join(t.TempDir(), "pebble")
	_, stderr, status := run(t, map[string]string{
		"CODEQ_CONFIG_PATH": writeFile(t, "port: 8080\nprot: 9090\npersistenceConfig:\n  path: "+data+"\n"),
	})
	if status != 1 || !strings.Contains(stderr, `line 2: unknown key "prot"`) {
		t.Fatalf("exit status %d, errors:\n%s\nwant 1 and the unknown key", status, stderr)
	}
	expectNotOpened(t, data)
}

// A start refuses what --validate refuses, in the same words.
func TestRunRejectsAnInvalidConfiguration(t *testing.T) {
	t.Parallel()
	invalid := basic(t)
	invalid.Env = "prod"
	invalid.WebhookHmacSecret = "" // which production needs
	text, err := invalid.YAML()
	if err != nil {
		t.Fatal(err)
	}
	_, validation, status := run(t, map[string]string{"CODEQ_CONFIG_PATH": writeFile(t, string(text))}, "--validate")
	if status != 1 || !strings.Contains(validation, "webhookHmacSecret is required in prod") {
		t.Fatalf("--validate: exit status %d, errors:\n%s\nwant 1 and the setting that is missing", status, validation)
	}
	if stderr := refused(t, invalid); !strings.Contains(stderr, validation) {
		t.Fatalf("the server says\n%s\nwant it to say what --validate does:\n%s", stderr, validation)
	}
}

// A server that cannot be built must leave nothing open: the same data
// directory starts once the configuration is fixed.
func TestRunReportsAServerThatCannotBeBuilt(t *testing.T) {
	t.Parallel()
	settings := basic(t)
	settings.ProducerAuthProvider = "no-such-provider"
	if stderr := refused(t, settings); !strings.Contains(stderr, "no-such-provider") {
		t.Fatalf("the server says %q, want the error that names the unknown auth provider", stderr)
	}

	settings.ProducerAuthProvider = "static"
	r := start(t, settings)
	r.createTask(t, producerToken)
	r.Stop()
}

func TestRunReportsAPortInUseAndClosesTheStores(t *testing.T) {
	t.Parallel()
	taken, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // it lasts as long as the test
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer taken.Close()
	settings := basic(t)
	settings.Port = taken.Addr().(*net.TCPAddr).Port

	// Every system has these words for it, and every language its own capitals.
	if stderr := refused(t, settings); !strings.Contains(strings.ToLower(stderr), syscall.EADDRINUSE.Error()) {
		t.Fatalf("the server says %q, want the address-in-use error", stderr)
	}

	// The stores were open when the listener failed; they are closed now.
	settings.Port = 0
	r := start(t, settings)
	r.createTask(t, producerToken)
	r.Stop()
}

func portOf(t *testing.T, address string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// taking returns the addresses of this machine, loopback apart, at which a
// connection to port is taken. An address that does not answer in a second is
// not among them.
func taking(t *testing.T, port string) []string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var taken []string
	for _, addr := range addrs {
		network, ok := addr.(*net.IPNet)
		if !ok || network.IP.IsLoopback() {
			continue
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(network.IP.String(), port), time.Second) //nolint:noctx // it has a timeout
		if err != nil {
			continue
		}
		_ = conn.Close()
		taken = append(taken, network.IP.String())
	}
	return taken
}

// A server that is given no address listens on every interface of its machine.
// With one it listens there and nowhere else: 127.0.0.1 keeps it to its own machine.
func TestRunListensAtItsAddressAndNowhereElse(t *testing.T) {
	t.Parallel()
	everywhere := &running{node.New(t, func(env map[string]string) { delete(env, "BIND_ADDR") })}
	everywhere.begin(t)
	if status, _ := everywhere.call(t, http.MethodGet, "/livez", "", ""); status != http.StatusOK {
		t.Fatalf("GET /livez of a server on every interface: status %d, want 200", status)
	}
	// What other machines can reach, as far as this one has such addresses.
	others := taking(t, portOf(t, everywhere.Address))
	if len(others) == 0 {
		t.Log("this machine takes connections at no address but loopback, so nothing shows who else a server is closed to")
	}

	settings := basic(t)
	settings.BindAddr = "127.0.0.1"
	local := start(t, settings)
	if status, _ := local.call(t, http.MethodGet, "/livez", "", ""); status != http.StatusOK {
		t.Fatalf("GET /livez of a server on loopback: status %d, want 200", status)
	}
	for _, addr := range others {
		if target := net.JoinHostPort(addr, portOf(t, local.Address)); !refusesConnections(target) {
			t.Errorf("a server with bindAddr 127.0.0.1 takes connections at %s", target)
		}
	}
	everywhere.Stop()
	local.Stop()
}

// Only the machine knows which addresses it has. One that it does not have stops
// the start like a port in use does, and leaves nothing open.
func TestRunReportsAnAddressTheMachineDoesNotHave(t *testing.T) {
	t.Parallel()
	settings := basic(t)
	settings.BindAddr = "192.0.2.1" // of a network for documents (RFC 5737), which no machine is in
	if stderr := refused(t, settings); !strings.Contains(strings.ToLower(stderr), syscall.EADDRNOTAVAIL.Error()) || !strings.Contains(stderr, settings.BindAddr) {
		t.Fatalf("the server says %q, want the error of an address that cannot be assigned, with the address in it", stderr)
	}

	settings.BindAddr = ""
	r := start(t, settings)
	r.createTask(t, producerToken)
	r.Stop()
}

// The number of shards is the one that a data directory was made with.
func TestRunRefusesADataDirectoryItCannotServe(t *testing.T) {
	t.Parallel()
	settings := basic(t)
	start(t, settings).Stop()
	settings.Persist("numShards", 4)
	stderr := refused(t, settings)
	if want := suite.PathOf(t, settings) + " was created with numShards 1 and the configuration says 4"; !strings.Contains(stderr, want) {
		t.Errorf("another number of shards: %s\nwant %q", stderr, want)
	}
}

func TestRunStopsOnSIGINTAndSIGTERM(t *testing.T) {
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			r := start(t, basic(t))
			r.createTask(t, producerToken)
			if status := r.Signal(sig); status != 0 {
				t.Fatalf("exit status %d after %s, want 0\n%s", status, sig, r.Log())
			}
			if !refusesConnections(r.Address) {
				t.Errorf("%s still accepts connections after %s", r.Address, sig)
			}
		})
	}
}

// Whoever does not want to wait for the requests in flight sends a second signal.
func TestASecondSignalEndsEveryWait(t *testing.T) {
	t.Parallel()
	r := start(t, basic(t))
	answered := r.stuckRequest(t)
	r.Send(syscall.SIGTERM)
	wait.Until(t, wait.DefaultTimeout, "the server to accept no more connections", func() bool { return refusesConnections(r.Address) })
	if !r.Running() {
		t.Fatalf("the server has ended with %d and a request in flight", r.Wait())
	}
	again := time.Now()
	if status := r.Signal(syscall.SIGTERM); status != 0 {
		t.Fatalf("exit status %d, want 0\n%s", status, r.Log())
	}
	if took := time.Since(again); took > 5*time.Second {
		t.Errorf("it took %s after the second signal", took)
	}
	expectCut(t, answered)
}
