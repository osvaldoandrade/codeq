package suite

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// EventReceiver is the server of a producer. It answers every callback with the
// same status and keeps it. It fails the test for one that does not fit the OpenAPI
// document.
type EventReceiver struct {
	T      *testing.T
	URL    string
	Status atomic.Int64
	Event  *openapi.Operation
	Mu     sync.Mutex
	Got    map[string][]Arrival // by task ID
}

// Arrival is a callback as it reached its receiver, and the answer it got.
type Arrival struct {
	Header http.Header
	Raw    string
	Body   map[string]any
	Answer int
}

// NewEventReceiver starts a receiver that answers with a status.
func NewEventReceiver(t *testing.T, status int) *EventReceiver {
	t.Helper()
	r := &EventReceiver{T: t, Event: openapi.API(t).Webhooks["taskEnded"], Got: map[string][]Arrival{}}
	r.Answer(status)
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)
	r.URL = server.URL
	return r
}

func (r *EventReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return // the server is gone, or the test has cut the connection
	}
	if err := r.Event.CheckDelivery(req.Header, raw); err != nil {
		r.T.Errorf("a callback does not fit api/openapi/codeq.v1.yaml: %v\n%v\n%s", err, req.Header, raw)
	}
	call := Arrival{Header: req.Header, Raw: string(raw), Answer: int(r.Status.Load())}
	_ = json.Unmarshal(raw, &call.Body)
	id, _ := TaskTold(call.Body)["id"].(string)
	r.Mu.Lock()
	r.Got[id] = append(r.Got[id], call)
	r.Mu.Unlock()
	w.WriteHeader(call.Answer)
}

// TaskTold returns the task of the event in the body of a callback.
func TaskTold(body map[string]any) map[string]any {
	task, _ := body["task"].(map[string]any)
	return task
}

// Answer sets the status of the answers from now on.
func (r *EventReceiver) Answer(status int) { r.Status.Store(int64(status)) }

// Of returns the callbacks for a task so far, in the order of their arrival.
func (r *EventReceiver) Of(taskID string) []Arrival {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	return slices.Clone(r.Got[taskID])
}

// Wait waits until n callbacks for a task have arrived and returns all of them.
func (r *EventReceiver) Wait(t *testing.T, taskID string, n int) []Arrival {
	t.Helper()
	wait.Until(t, WakeupTimeout, strconv.Itoa(n)+" callbacks for "+taskID, func() bool { return len(r.Of(taskID)) >= n })
	return r.Of(taskID)
}

// ExpectFields checks some of the fields of an object.
func ExpectFields(t *testing.T, what string, got, want map[string]any) {
	t.Helper()
	for field, value := range want {
		if n, isInt := value.(int); isInt {
			value = float64(n)
		}
		if got[field] != value {
			t.Errorf("%s: %s is %v, want %v", what, field, got[field], value)
		}
	}
}

// NoLimit leaves it to the window how often a callback is sent, as the default does.
const NoLimit = 0

// TellsReceivers makes a server call the receivers of a test, and try each
// callback as often as given.
func TellsReceivers(attempts int) func(*node.Settings) {
	return func(cfg *node.Settings) {
		cfg.Webhooks = LocalReceivers()
		cfg.ResultWebhookMaxAttempts = attempts
	}
}
