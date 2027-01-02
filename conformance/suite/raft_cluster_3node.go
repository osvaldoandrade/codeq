package suite

import (
	"context"
	"encoding/json"
	"io"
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
			if status, answer := askBriefly(req); status == http.StatusAccepted {
				var out struct{ ID string }
				if err := json.Unmarshal(answer, &out); err != nil || out.ID == "" {
					t.Fatalf("%s has created a task and answers %s", n.ID, answer)
				}
				return n, out.ID
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no leader elected within %s", timeout)
	return nil, ""
}

// askBriefly sends a request to a node that may have no leader, and does not wait long for it.
// Without an answer the status is 0.
func askBriefly(req *http.Request) (status int, answer []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	if answer, err = io.ReadAll(resp.Body); err != nil {
		return 0, nil
	}
	return resp.StatusCode, answer
}

// ReadAll returns what is left to read.
func ReadAll(r io.Reader) string {
	all, _ := io.ReadAll(r)
	return string(all)
}
