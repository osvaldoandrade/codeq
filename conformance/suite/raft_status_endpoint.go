package suite

import (
	"encoding/json"
	"net/http"
	"testing"
)

// RaftStatusResp mirrors the controller's JSON shape so the test can
// decode it without importing the internal controllers package.
type RaftStatusResp struct {
	Enabled   bool `json:"enabled"`
	NumGroups int  `json:"numGroups"`
	Groups    []struct {
		ShardIdx       int    `json:"shardIdx"`
		IsLeader       bool   `json:"isLeader"`
		Standing       string `json:"standing"`
		SelfID         string `json:"selfId"`
		SelfAddr       string `json:"selfAddr"`
		LeaderID       string `json:"leaderId"`
		LeaderAddr     string `json:"leaderAddr"`
		LeaderHTTPAddr string `json:"leaderHTTPAddr"`
		HasLeader      bool   `json:"hasLeader"`
	} `json:"groups"`
}

// GetStatus reads the status of Raft from a server.
func GetStatus(t *testing.T, baseURL string) RaftStatusResp {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/codeq/raft/status", nil)
	req.Header.Set("Authorization", "Bearer dev-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("status request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want 200, got %d", resp.StatusCode)
	}
	var out RaftStatusResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}
