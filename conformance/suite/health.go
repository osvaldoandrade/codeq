package suite

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// HealthGet calls an endpoint the way a probe does: without a token. It reads
// the body to its end and closes it, so the polling loops below reuse one
// connection per node instead of opening one per request.
func HealthGet(t *testing.T, baseURL, path string) (int, string) {
	t.Helper()
	response, err := http.Get(baseURL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("GET %s: read body: %v", path, err)
	}
	return response.StatusCode, string(body)
}

// ExpectLive checks the liveness answer, which depends on nothing.
func ExpectLive(t *testing.T, baseURL string) {
	t.Helper()
	if status, body := HealthGet(t, baseURL, "/livez"); status != http.StatusOK || body != "{\"status\":\"ok\"}" {
		t.Fatalf("GET /livez = %d %s, want 200 %s", status, body, "{\"status\":\"ok\"}")
	}
}

// readyTimeout is longer than the ten seconds after which a leader tries at the latest to
// reach a node again that was away. It waits longer each time that it has failed.
const readyTimeout = 30 * time.Second

// WaitReadiness polls a readiness endpoint until it gives the wanted answer.
// The server bounds a probe to one second, so on a stalled machine a single
// request may report a check as timeout; the wanted answer must still come.
func WaitReadiness(t *testing.T, baseURL, path string, wantStatus int, wantBody string) {
	t.Helper()
	var status int
	var body string
	if !wait.Poll(readyTimeout, func() bool {
		status, body = HealthGet(t, baseURL, path)
		return status == wantStatus && body == wantBody
	}) {
		t.Fatalf("GET %s = %d %s, want %d %s", path, status, body, wantStatus, wantBody)
	}
}
