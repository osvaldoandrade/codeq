package suite

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// CaptureSink is an http.Handler that buffers every webhook POST keyed
// by the task. Tests pull entries with wait() to dodge delivery races.
type CaptureSink struct {
	Mu sync.Mutex
	// per-taskID single-shot channel; created lazily on first wait.
	Pending map[string]chan map[string]any
	// stash payloads that arrived before wait() registered the channel.
	Stash map[string][]map[string]any
}

// NewCaptureSink returns a receiver that has got nothing yet.
func NewCaptureSink() *CaptureSink {
	return &CaptureSink{
		Pending: make(map[string]chan map[string]any),
		Stash:   make(map[string][]map[string]any),
	}
}

func (s *CaptureSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	defer r.Body.Close()
	var payload map[string]any
	_ = json.Unmarshal(b, &payload)
	id, _ := TaskTold(payload)["id"].(string)
	if id == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	s.Mu.Lock()
	if ch, ok := s.Pending[id]; ok {
		// Non-blocking send; if a previous payload was already queued,
		// drop the duplicate so the test sees the first one.
		select {
		case ch <- payload:
		default:
		}
	} else {
		s.Stash[id] = append(s.Stash[id], payload)
	}
	s.Mu.Unlock()

	w.WriteHeader(http.StatusOK)
}

// Wait blocks until a webhook for the given task lands or timeout fires.
func (s *CaptureSink) Wait(t *testing.T, taskID string, timeout time.Duration) map[string]any {
	t.Helper()
	s.Mu.Lock()
	if buf := s.Stash[taskID]; len(buf) > 0 {
		payload := buf[0]
		s.Stash[taskID] = buf[1:]
		s.Mu.Unlock()
		return payload
	}
	ch, ok := s.Pending[taskID]
	if !ok {
		ch = make(chan map[string]any, 1)
		s.Pending[taskID] = ch
	}
	s.Mu.Unlock()

	select {
	case payload := <-ch:
		return payload
	case <-time.After(timeout):
		t.Fatalf("timeout waiting for webhook for task %s", taskID)
		return nil
	}
}

// ClaimTaskByID claims a task, which has to be this one.
func ClaimTaskByID(t *testing.T, base, wantID string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/codeq/tasks/claim", strings.NewReader(`{"commands":["GENERATE_MASTER"],"leaseSeconds":60,"waitSeconds":0}`))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("claim: expected 200, got %d", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if got, _ := out["id"].(string); got != wantID {
		t.Fatalf("claim returned wrong task: got %s, want %s", got, wantID)
	}
}
