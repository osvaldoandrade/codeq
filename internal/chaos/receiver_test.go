//go:build chaos && unix

package chaos

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// receiver is the server that the webhooks of the workload name. It records every
// callback. One in eight events it refuses when they arrive for the first time, and
// another one in eight it leaves without an answer, so the server has to send them
// again.
type receiver struct {
	history *History
	server  *httptest.Server

	mu   sync.Mutex
	seen map[string]bool
}

func newReceiver(h *History) *receiver {
	r := &receiver{history: h, seen: map[string]bool{}}
	r.server = httptest.NewServer(r)
	return r
}

// webhook returns the URL that a create of the workload names, or "" for the half
// of the creates that name none. The copies of one create name the same.
func (r *receiver) webhook(logical string) string {
	if portion(logical, 2) != 0 {
		return ""
	}
	return r.server.URL + "/callback"
}

// portion puts a key into one of n equal portions, always the same one.
func portion(key string, n uint32) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32() % n
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	op := Op{Kind: KindCallback, Client: "receiver", Start: time.Now()}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return // the sender was killed before it had sent the whole callback
	}
	op.TaskID, op.Event, err = readCallback(req.Header, body)
	switch roll := portion(cmp.Or(op.Event.ID, op.TaskID), 8); {
	case err != nil:
		op.Outcome, op.Status, op.Error = Rejected, http.StatusBadRequest, err.Error()
	case roll == 0 && r.first(op):
		op.Outcome, op.Status, op.Error = Rejected, http.StatusServiceUnavailable, "refused the first time"
	case roll == 1 && r.first(op):
		op.Outcome, op.Error = Unknown, "left without an answer the first time"
	default:
		op.Outcome, op.Status = Ack, http.StatusNoContent
	}
	op.End = time.Now()
	r.history.Append(op)
	if op.Outcome == Unknown {
		panic(http.ErrAbortHandler) // closes the connection without an answer
	}
	w.WriteHeader(op.Status)
}

// first reports whether a callback arrives for the first time.
func (r *receiver) first(op Op) bool {
	key := cmp.Or(op.Event.ID, op.TaskID)
	r.mu.Lock()
	defer r.mu.Unlock()
	again := r.seen[key]
	r.seen[key] = true
	return !again
}

// readCallback returns the task that a callback is about and what it says of it.
// The body of a release before v0.9.0 is not an event, but it names the task too.
func readCallback(header http.Header, body []byte) (string, *Event, error) {
	digest := sha256.Sum256(body)
	event := &Event{ID: header.Get("X-CodeQ-Event-Id"), Digest: hex.EncodeToString(digest[:8])}
	event.Attempt, _ = strconv.Atoi(header.Get("X-CodeQ-Delivery-Attempt"))
	var w struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Task struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"task"`
		Result struct {
			Token string `json:"token"`
		} `json:"result"`
		Error  string `json:"error"`
		TaskID string `json:"taskId"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &w); err != nil {
		return "", event, fmt.Errorf("a callback that is no JSON object: %w", err)
	}
	event.Type = w.Type
	event.Result = Result{Status: cmp.Or(w.Task.Status, w.Status), Token: cmp.Or(w.Result.Token, strings.TrimPrefix(w.Error, tokenPrefix)), Error: w.Error}
	task := cmp.Or(w.Task.ID, w.TaskID)
	switch {
	case task == "":
		return "", event, errors.New("a callback that names no task")
	case w.ID != event.ID:
		return task, event, fmt.Errorf("a callback with event %q in its header and event %q in its body", event.ID, w.ID)
	}
	return task, event, nil
}

func (r *receiver) close() { r.server.Close() }

func TestReceiver_TakesSomeCallbacksOnlyTheSecondTime(t *testing.T) {
	h := &History{}
	r := newReceiver(h)
	defer r.close()
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	const events = 64
	for n := range events {
		id := strconv.Itoa(n)
		for sent := 1; ; sent++ {
			body := fmt.Sprintf(`{"id":"e%s","type":"task.failed","task":{"id":"t%s","status":"FAILED"},"result":null,"error":%q}`, id, id, tokenPrefix+"r"+id)
			req, err := http.NewRequest(http.MethodPost, r.server.URL+"/callback", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-CodeQ-Event-Id", "e"+id)
			req.Header.Set("X-CodeQ-Delivery-Attempt", strconv.Itoa(sent))
			resp, err := client.Do(req)
			if err != nil {
				continue // the receiver broke the connection
			}
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusNoContent {
				break
			}
		}
	}
	tally := Summarize(h.Ops(), DefaultOptions())
	if tally.Told != events || tally.ToldLate == 0 || tally.ToldLate == events || tally.ToldAgain != 0 {
		t.Errorf("told %d, late %d, again %d; want all %d, some of them late, none twice", tally.Told, tally.ToldLate, tally.ToldAgain, events)
	}
	if c := tally.Counts[KindCallback]; c[Rejected] == 0 || c[Unknown] == 0 {
		t.Errorf("answers %v; want some that refuse and some that are missing", c)
	}
	want := Event{ID: "e63", Attempt: 1, Type: eventFailed, Result: Result{Status: StatusFailed, Token: "r63", Error: tokenPrefix + "r63"}}
	last := h.Ops()[h.Len()-1]
	want.Attempt, want.Digest = last.Event.Attempt, last.Event.Digest
	if last.TaskID != "t63" || *last.Event != want || last.Event.Digest == "" {
		t.Errorf("recorded task %q with event %+v, want t63 with %+v", last.TaskID, *last.Event, want)
	}
}

func TestReadCallback(t *testing.T) {
	header := http.Header{}
	header.Set("X-CodeQ-Event-Id", "e1")
	for body, want := range map[string]string{
		`{"id":"e1","task":{"id":"t1"}}`: "",
		`{"id":"e2","task":{"id":"t1"}}`: `event "e1" in its header and event "e2"`,
		`{"id":"e1"}`:                    "names no task",
		`[]`:                             "no JSON object",
	} {
		_, event, err := readCallback(header, []byte(body))
		if event == nil || (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s was read as %+v, %v; want the error %q", body, event, err, want)
		}
	}
	// What a cluster sends that does not keep its callbacks.
	task, event, err := readCallback(http.Header{}, []byte(`{"taskId":"t2","status":"COMPLETED","result":{"token":"r2"}}`))
	if err != nil || task != "t2" || event.ID != "" || event.Result != (Result{Status: StatusCompleted, Token: "r2"}) {
		t.Errorf("the body of an older release was read as task %q, %+v, %v", task, event, err)
	}
}
