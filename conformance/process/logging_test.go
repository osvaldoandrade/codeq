package process

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// startFile runs a server whose configuration file is body, with env.
func startFile(t *testing.T, body string, env map[string]string) *running {
	t.Helper()
	r := withFile(t, body, env)
	r.begin(t)
	return r
}

// logFile is the configuration of a server with static tokens whose log
// settings are level and format.
func logFile(t *testing.T, level, format string) string {
	t.Helper()
	return fmt.Sprintf(`
logLevel: %s
logFormat: %s
persistenceConfig:
  path: %s
storage:
  reserveBytes: 0
  admissionMaxUsedFraction: 1
producerAuthProvider: static
producerAuthConfig: %s
workerAuthProvider: static
workerAuthConfig: %s
`, level, format, filepath.Join(t.TempDir(), "pebble"), producerAuthConfig, workerAuthConfig)
}

func TestDebugAndTextTakeEffect(t *testing.T) {
	t.Parallel()
	b := startFile(t, logFile(t, "debug", "text"), nil)
	// A lease that expires gives the reaper something to do, which it mentions
	// at the debug level.
	status, body, err := tryCall(http.MethodPost, b.URL()+"/v1/codeq/tasks", producerToken, `{"command":"RENDER","payload":{}}`)
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("create: status %d, body %s, %v", status, body, err)
	}
	status, body, err = tryCall(http.MethodPost, b.URL()+"/v1/codeq/tasks/claim", workerToken, `{"commands":["RENDER"],"leaseSeconds":1}`)
	if err != nil || status != http.StatusOK {
		t.Fatalf("claim: status %d, body %s, %v", status, body, err)
	}
	wait.Until(t, runTimeout, "a debug line", func() bool {
		for _, line := range b.lines() {
			if strings.Contains(line, `level=DEBUG msg="reaper tick"`) {
				return true
			}
		}
		return false
	})
	b.Stop()
	loaded := false
	for _, line := range b.lines() {
		if !strings.HasPrefix(line, "time=") || !strings.Contains(line, " level=") {
			t.Errorf("not a line of the text format: %q", line)
		}
		loaded = loaded || strings.Contains(line, `level=INFO msg="configuration loaded" env=dev port=`)
	}
	if !loaded {
		t.Errorf("no line says what was loaded:\n%s", strings.Join(b.lines(), "\n"))
	}
}

// The environment wins over the file, as for every setting. A refused create
// is logged by a package that uses the default logger, which has to follow
// the settings too.
func TestWarnAndJSONTakeEffect(t *testing.T) {
	t.Parallel()
	b := startFile(t, logFile(t, "debug", "text"), map[string]string{"LOG_LEVEL": "WARN", "LOG_FORMAT": "json"})
	status, body, err := tryCall(http.MethodPost, b.URL()+"/v1/codeq/tasks", producerToken, `{"command":"cf-internal","payload":{}}`)
	if err != nil || status != http.StatusForbidden {
		t.Fatalf("create of a reserved command: status %d, body %s, %v; want 403", status, body, err)
	}
	b.Stop()
	refused := false
	for _, line := range b.lines() {
		var record struct {
			Level   string `json:"level"`
			Message string `json:"msg"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Errorf("not a line of the json format: %q", line)
		}
		if record.Level != "WARN" && record.Level != "ERROR" {
			t.Errorf("logLevel warn lets this line through: %s", line)
		}
		refused = refused || record.Message == "reserved command create refused"
	}
	if !refused {
		t.Errorf("the refused create was not logged:\n%s", strings.Join(b.lines(), "\n"))
	}
}

// Raft writes to the log of the server, not past it, and says for which shard.
func TestRaftFollowsTheLogSettings(t *testing.T) {
	t.Parallel()
	addr := node.Addresses(t, 1)[0]
	b := startFile(t, logFile(t, "info", "json"), map[string]string{
		"PERSISTENCE_CONFIG": fmt.Sprintf(`{"path":%q,"numShards":2}`, filepath.Join(t.TempDir(), "pebble")),
		"RAFT_ENABLED":       "true", "RAFT_MUX_ENABLED": "true", "RAFT_BOOTSTRAP": "true",
		"RAFT_SELF_ID": "a", "RAFT_BIND_ADDR": addr, "RAFT_PEERS": "a=" + addr,
	})
	wait.Until(t, runTimeout, "leaders for both shards", func() bool {
		status, _, err := tryCall(http.MethodGet, b.URL()+"/readyz", "", "")
		return err == nil && status == http.StatusOK
	})
	b.Stop()
	leads := make(map[int]bool)
	for _, line := range b.lines() {
		var r struct {
			Level, Msg string
			Shard      int
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil || r.Level == "DEBUG" {
			t.Errorf("not a line of the json format at the info level: %q", line)
		}
		if r.Msg == "raft: entering leader state" {
			leads[r.Shard] = true
		}
	}
	if !leads[0] || !leads[1] {
		t.Errorf("the log says that these shards got a leader: %v", leads)
	}
	if errs := b.Errors(); strings.Contains(errs, "raft") {
		t.Errorf("Raft writes to the standard error:\n%s", errs)
	}
}

// The access log is off unless somebody asks for it, and then it does not follow
// the level of the other lines.
func TestTheAccessLogIsThereWhenItIsAskedFor(t *testing.T) {
	t.Parallel()
	for _, setting := range []string{"", "true"} {
		b := startFile(t, logFile(t, "error", "json"), map[string]string{"ACCESS_LOG": setting})
		status, body, err := tryCall(http.MethodPost, b.URL()+"/v1/codeq/tasks", producerToken, `{"command":"RENDER","payload":{"card":"4111-1111"},"taskId":"order-17"}`)
		if err != nil || status != http.StatusAccepted {
			t.Fatalf("create: status %d, body %s, %v", status, body, err)
		}
		if status, _, err = tryCall(http.MethodGet, b.URL()+"/v1/codeq/tasks/order-17", producerToken, ""); err != nil || status != http.StatusOK {
			t.Fatalf("read: status %d, %v", status, err)
		}
		b.Stop()
		var logged []string
		for _, line := range b.lines() {
			for _, private := range []string{producerToken, "4111-1111", "order-17"} {
				if strings.Contains(line, private) {
					t.Errorf("the log has %q: %s", private, line)
				}
			}
			var r struct {
				Event, Method, Route, TenantID, RequestID string
				Status                                    int
			}
			if json.Unmarshal([]byte(line), &r) == nil && r.Event == "codeq_request" && r.Route != "/livez" { // which asks whether the server is up
				logged = append(logged, fmt.Sprintf("%s %s %d for %s", r.Method, r.Route, r.Status, r.TenantID))
				if r.RequestID == "" {
					t.Errorf("no request ID: %s", line)
				}
			}
		}
		var want []string
		if setting == "true" {
			want = []string{"POST /v1/codeq/tasks 202 for acme", "GET /v1/codeq/tasks/:id 200 for acme"}
		}
		if !slices.Equal(logged, want) {
			t.Errorf("ACCESS_LOG=%q: the requests in the log are %q, want %q", setting, logged, want)
		}
	}
}
