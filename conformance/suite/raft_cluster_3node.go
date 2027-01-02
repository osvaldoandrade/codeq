package suite

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// StartRaftNode starts one node. Its producer token names cf-logs for the
// absolute-expiry failover test: an ADMIN role alone never creates a reserved
// cf- command (CFP-122 contracts §8).
func StartRaftNode(t *testing.T, id string, peers map[string]string, bootstrap bool, fsync ...bool) *Voter {
	t.Helper()
	return StartVoterAt(t, t.TempDir()+"/pebble", id, peers, bootstrap, len(fsync) > 0 && fsync[0])
}

// WaitForLeader polls each node's REST surface until a write succeeds.
// A POST /v1/codeq/tasks against a follower returns 5xx (ErrNotLeader)
// or hangs on raft.Apply; against the leader it returns 202.
func WaitForLeader(t *testing.T, nodes []*Voter, timeout time.Duration) (*Voter, string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	body := `{"command":"GENERATE_MASTER","payload":{"probe":"leader"},"priority":5}`
	for time.Now().Before(deadline) {
		for _, n := range nodes {
			if n.Closed.Load() {
				continue
			}
			req, _ := http.NewRequest(http.MethodPost, n.URL()+"/v1/codeq/tasks", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer dev-token")
			req.Header.Set("Content-Type", "application/json")
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			req = req.WithContext(ctx)
			resp, err := http.DefaultClient.Do(req)
			cancel()
			if err != nil {
				continue
			}
			respBody := ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusAccepted {
				var out map[string]any
				_ = json.Unmarshal([]byte(respBody), &out)
				id, _ := out["id"].(string)
				return n, id
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no leader elected within %s", timeout)
	return nil, ""
}

// ReadAll returns what is left to read.
func ReadAll(r interface{ Read([]byte) (int, error) }) string {
	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	return string(buf[:n])
}
