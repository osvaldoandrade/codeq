package suite

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// FwdResp is what a node of a Trio has answered.
type FwdResp struct {
	Status int
	Header http.Header
	Raw    string
	Body   map[string]any
}

// NoRedirectClient returns a redirect as it is, in place of following it.
var NoRedirectClient = &http.Client{
	Timeout:       60 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Call sends a request to one node.
func (c *Trio) Call(node int, method, path, token string, body any, headers map[string]string) FwdResp {
	c.T.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, c.Nodes[node].URL()+path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := NoRedirectClient.Do(req)
	if err != nil {
		c.T.Fatalf("%s %s on %s: %v", method, path, c.Nodes[node].ID, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	r := FwdResp{Status: resp.StatusCode, Header: resp.Header, Raw: strings.TrimSpace(string(raw))}
	_ = json.Unmarshal(raw, &r.Body)
	if r.Status >= 300 && r.Status < 400 || resp.Header.Get("Location") != "" {
		c.T.Fatalf("%s %s on %s surfaced a redirect: %d %v", method, path, c.Nodes[node].ID, r.Status, resp.Header)
	}
	ExpectDocumentedError(c.T, r.Status, r.Body, r.Raw, method+" "+path+" on "+c.Nodes[node].ID)
	return r
}

// Expect fails the test unless an answer has a status, and a code of an error unless that is
// empty.
func (c *Trio) Expect(r FwdResp, status int, errCode, label string) {
	c.T.Helper()
	if r.Status != status {
		c.T.Fatalf("%s: status %d, want %d (body %s)", label, r.Status, status, r.Raw)
	}
	if errCode != "" && r.Body["error"] != errCode {
		c.T.Fatalf("%s: error %v, want %q", label, r.Body["error"], errCode)
	}
	if errCode == "leader_unavailable" && r.Header.Get("Retry-After") != "1" {
		c.T.Fatalf("%s: Retry-After = %q", label, r.Header.Get("Retry-After"))
	}
	// An ambiguous outcome (the leader may have applied the request) never
	// invites a blind retry.
	if (errCode == "leader_forward_timeout" || errCode == "leader_forward_interrupted") && r.Header.Get("Retry-After") != "" {
		c.T.Fatalf("%s: ambiguous answer carries Retry-After %q", label, r.Header.Get("Retry-After"))
	}
}

// Create creates a task through one node and returns its ID.
func (c *Trio) Create(node int, token, command string) string {
	c.T.Helper()
	r := c.Call(node, http.MethodPost, "/v1/codeq/tasks", token, map[string]any{fieldCommand: command, fieldPayload: map[string]any{"k": "v"}}, nil)
	c.Expect(r, http.StatusAccepted, "", "create on "+c.Nodes[node].ID)
	id, _ := r.Body["id"].(string)
	return id
}

// Claim asks one node for a task, and waits for one for some seconds.
func (c *Trio) Claim(node int, token string, wait int) FwdResp {
	c.T.Helper()
	return c.Call(node, http.MethodPost, "/v1/codeq/tasks/claim", token, map[string]any{fieldCommands: []string{fwdCommand}, fieldLease: 60, "waitSeconds": wait}, nil)
}

// BatchItems returns what a batch says about each of its tasks.
func BatchItems(t *testing.T, r FwdResp, label string) []map[string]any {
	t.Helper()
	list, _ := r.Body["results"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, v := range list {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%s: malformed item in %s", label, r.Raw)
		}
		out = append(out, m)
	}
	return out
}
