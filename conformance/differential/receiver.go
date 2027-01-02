package differential

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// secrets are what the servers sign their callbacks with. Both get the same webhooks, and
// the signature says which of them has sent a callback.
var secrets = [2]string{"the secret of the reference", "the secret of the server under test"}

// receiver takes the callbacks. Its paths are /<answer>/<run>/..., and the first part says
// what it answers.
type receiver struct {
	server *httptest.Server

	mu sync.Mutex
	// got has the callbacks of each run that somebody still waits for. mu guards it.
	got map[string]*[2][]callback
}

// callback is a request of a server, as text, and when its event was.
type callback struct {
	event, text string
	at          time.Time
}

var verdicts = map[string]int{"ok": http.StatusNoContent, "broken": http.StatusInternalServerError, "moved": http.StatusFound}

func newReceiver(tb testing.TB) *receiver {
	tb.Helper()
	r := &receiver{got: map[string]*[2][]callback{}}
	r.server = httptest.NewServer(r)
	tb.Cleanup(r.server.Close)
	return r
}

// told are the headers of a callback that say something about it.
var told = []string{"Content-Type", "X-Codeq-Event-Id", "X-Codeq-Delivery-Attempt", "X-Codeq-Timestamp", "Traceparent", "Tracestate", authorization}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	parts := strings.Split(req.URL.Path, "/")
	body, err := io.ReadAll(req.Body)
	if err != nil || len(parts) < 3 {
		http.Error(w, "no such webhook", http.StatusBadRequest)
		return
	}
	text := []string{req.Method + " " + req.URL.RequestURI()}
	for _, name := range told {
		value := strings.Join(req.Header.Values(name), ", ")
		if name == "X-Codeq-Timestamp" {
			value = inWords(value)
		}
		text = append(text, name+": "+value)
	}
	from, signed := signer(req.Header, body)
	r.mu.Lock()
	if got := r.got[parts[2]]; got != nil && signed {
		got[from] = append(got[from], callback{req.Header.Get("X-Codeq-Event-Id"), strings.Join(append(text, string(body)), "\n"), occurred(body)})
	}
	r.mu.Unlock()
	if !signed {
		http.Error(w, "the signature is wrong", http.StatusForbidden)
		return
	}
	if parts[1] == "moved" {
		w.Header().Set("Location", "/ok/"+parts[2])
	}
	w.WriteHeader(verdicts[parts[1]])
}

// occurred returns when the event was that a callback tells of.
func occurred(body []byte) time.Time {
	var event struct{ OccurredAt time.Time }
	if json.Unmarshal(body, &event) != nil {
		return time.Time{} // the comparison of the texts shows what is wrong
	}
	return event.OccurredAt
}

// inWords writes a time in Unix seconds in the form in which the matcher knows a time.
func inWords(unix string) string {
	var at int64
	if _, err := fmt.Sscan(unix, &at); err != nil {
		return unix
	}
	return time.Unix(at, 0).UTC().Format(time.RFC3339)
}

// signer returns the server whose secret a callback is signed with.
func signer(header http.Header, body []byte) (side, bool) {
	for _, s := range sides {
		mac := hmac.New(sha256.New, []byte(secrets[s]))
		fmt.Fprintf(mac, "%s.%s", header.Get("X-Codeq-Timestamp"), body)
		if header.Get("X-Codeq-Signature") == hex.EncodeToString(mac.Sum(nil)) {
			return s, true
		}
	}
	return judge, false
}

// expect keeps the callbacks of a run from now on, and take returns them.
func (r *receiver) expect(run string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got[run] = &[2][]callback{}
}

func (r *receiver) take(run string) [2][]callback {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := *r.got[run]
	delete(r.got, run)
	return got
}

// callbacks compares what the receiver got from both servers. Events arrive in any order, also
// the two of a task that has ended, was requeued and has ended again. So they are compared
// task by task, in the order in which they were, and the attempts to tell of one event in the
// order in which they came.
func (m *matcher) callbacks(got [2][]callback) []string {
	var byTask [2]map[string][]string
	for _, s := range sides {
		byTask[s] = map[string][]string{}
		slices.SortStableFunc(got[s], func(a, b callback) int { return a.at.Compare(b.at) })
		for _, c := range got[s] {
			task := m.taskOf(s, c.event)
			byTask[s][task] = append(byTask[s][task], c.text)
		}
	}
	var found []string
	for task, texts := range byTask[judge] {
		others := byTask[candidate][task]
		delete(byTask[candidate], task)
		if len(others) != len(texts) {
			found = append(found, fmt.Sprintf("the reference told of %s %d times, and the other server %d times: %q against %q", task, len(texts), len(others), texts, others))
			continue
		}
		for i := range texts {
			if why := m.text(texts[i], others[i]); why != "" {
				found = append(found, fmt.Sprintf("the callbacks of %s differ: %s", task, why))
			}
		}
	}
	for task, texts := range byTask[candidate] {
		found = append(found, fmt.Sprintf("only the server under test told of %s: %q", task, texts))
	}
	slices.Sort(found)
	return found
}

// taskOf returns the task of an event, with the ID that the reference has for it. What stands
// in front of it is a hash of times, which no two servers share.
func (m *matcher) taskOf(s side, event string) string {
	const hash = len("evt-0123456789abcdef-")
	if len(event) <= hash {
		return event
	}
	return m.canonical(s, event[hash:])
}
