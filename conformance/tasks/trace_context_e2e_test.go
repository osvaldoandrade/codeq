package tasks

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

const (
	headerTraceParent = "traceparent"
	headerTraceState  = "tracestate"
	keyTraceParent    = "traceParent"
	keyTraceState     = "traceState"
	// namedTraceParent is the trace a create names in its body, next to the
	// one of its headers (spans.TraceParent).
	namedTraceParent = "00-11111111111111111111111111111111-2222222222222222-00"
	namedTraceState  = "a=b"
)

// TestTraceContextE2E runs a server that records no spans, which is the
// default: the trace context passes through it unchanged.
func TestTraceContextE2E(t *testing.T) {
	t.Parallel()
	spans.Discard(t)
	s := suite.With(t, func(cfg *node.Settings) { cfg.MaxAttemptsDefault = 1 })
	t.Run("from the headers of the create", func(t *testing.T) { s.T = t; traceFromHeaders(s) })
	t.Run("named by the create", func(t *testing.T) { s.T = t; traceFromFields(s) })
	t.Run("on the producer stream", func(t *testing.T) { s.T = t; traceOnTheStream(s) })
	t.Run("into every callback", func(t *testing.T) { s.T = t; traceIntoCallbacks(s) })
}

// expectTrace checks the trace context of a task as an answer shows it. An
// empty one is absent.
func expectTrace(s *suite.Suite, task map[string]any, parent, state, label string) {
	s.T.Helper()
	for key, want := range map[string]string{keyTraceParent: parent, keyTraceState: state} {
		got, present := task[key]
		if want == "" && present || want != "" && got != want {
			s.T.Fatalf("%s: %s = %v, want %q (task %v)", label, key, got, want, task)
		}
	}
}

// expectTraceOnStream claims the next tasks of command on the worker stream.
func expectTraceOnStream(s *suite.Suite, command string, count int32, parent, state string) {
	s.T.Helper()
	tasks := streamAssignment(s, command, count)
	if len(tasks) != int(count) {
		s.T.Fatalf("asked the worker stream for %d tasks, got %d", count, len(tasks))
	}
	for _, task := range tasks {
		if task.GetTraceParent() != parent || task.GetTraceState() != state {
			s.T.Fatalf("task on the worker stream has the trace context %q %q, want %q %q", task.GetTraceParent(), task.GetTraceState(), parent, state)
		}
	}
}

// createTraced sends body with the trace context of spans in its headers.
func createTraced(s *suite.Suite, path string, body any) suite.ApiResult {
	s.T.Helper()
	return s.CallWith(http.MethodPost, path, suite.StaticProducer, body, headerTraceParent, spans.TraceParent, headerTraceState, spans.TraceState)
}

func traceFromHeaders(s *suite.Suite) {
	const command = "trace-headers"
	item := map[string]any{"command": command, "payload": 1}
	created := createTraced(s, "/v1/codeq/tasks", item)
	s.Expect(created, http.StatusAccepted, "", "create")
	expectTrace(s, created.Body, spans.TraceParent, spans.TraceState, "answer to the create")
	expectTrace(s, claimOf(s, command), spans.TraceParent, spans.TraceState, "claimed")

	s.Expect(createTraced(s, "/v1/codeq/tasks/batch", map[string]any{"tasks": []any{item, item, item, item, item}}), http.StatusOK, "", "batch create")
	claimed := s.Call(http.MethodPost, pathBatch, suite.StaticWorker, map[string]any{"commands": []string{command}, "count": 2})
	s.Expect(claimed, http.StatusOK, "", "batch claim")
	tasks, _ := claimed.Body["tasks"].([]any)
	if len(tasks) != 2 {
		s.T.Fatalf("batch claim %s, want 2 tasks", claimed.Raw)
	}
	for _, raw := range tasks {
		task, _ := raw.(map[string]any)
		expectTrace(s, task, spans.TraceParent, spans.TraceState, "task of the batch claim")
	}
	expectTraceOnStream(s, command, 1, spans.TraceParent, spans.TraceState)
	expectTraceOnStream(s, command, 2, spans.TraceParent, spans.TraceState)

	// A request without a trace creates a task without one.
	s.CreateTask(suite.StaticProducer, command)
	expectTrace(s, claimOf(s, command), "", "", "task without a trace")
	s.CreateTask(suite.StaticProducer, command)
	expectTraceOnStream(s, command, 1, "", "")
}

func traceFromFields(s *suite.Suite) {
	const command = "trace-fields"
	item := func(fields map[string]any) map[string]any {
		body := map[string]any{"command": command, "payload": 1}
		maps.Copy(body, fields)
		return body
	}
	cases := []struct {
		fields        map[string]any
		parent, state string
	}{
		{map[string]any{keyTraceParent: namedTraceParent, keyTraceState: namedTraceState}, namedTraceParent, namedTraceState},
		{map[string]any{keyTraceParent: namedTraceParent}, namedTraceParent, ""},
		{nil, spans.TraceParent, spans.TraceState},
		// A value that is not valid does not cost the task: it counts as absent.
		{map[string]any{keyTraceParent: "garbage", keyTraceState: namedTraceState}, spans.TraceParent, spans.TraceState},
	}
	items := make([]any, len(cases))
	for i, tc := range cases {
		items[i] = item(tc.fields)
		s.Expect(createTraced(s, "/v1/codeq/tasks", items[i]), http.StatusAccepted, "", "create")
		expectTrace(s, claimOf(s, command), tc.parent, tc.state, "claimed")
	}
	s.Expect(createTraced(s, "/v1/codeq/tasks/batch", map[string]any{"tasks": items}), http.StatusOK, "", "batch create")
	for _, tc := range cases {
		expectTrace(s, claimOf(s, command), tc.parent, tc.state, "created in a batch and claimed")
	}
	// A client that sends no header can name the trace as well.
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, items[0]), http.StatusAccepted, "", "create without headers")
	expectTraceOnStream(s, command, 1, namedTraceParent, namedTraceState)
}

func traceOnTheStream(s *suite.Suite) {
	const command = "trace-stream"
	for _, tc := range []struct{ sent, sentState, parent, state string }{
		{spans.TraceParent, spans.TraceState, spans.TraceParent, spans.TraceState},
		{spans.TraceParent, "", spans.TraceParent, ""},
		{"", "", "", ""},
		{"garbage", spans.TraceState, "", ""},
	} {
		for range 2 {
			ack := s.StreamCreateTask(suite.StaticProducer, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`), TraceParent: tc.sent, TraceState: tc.sentState})
			if !ack.GetOk() {
				s.T.Fatalf("create with trace_parent %q: %v", tc.sent, ack)
			}
		}
		expectTrace(s, claimOf(s, command), tc.parent, tc.state, "created on the stream, claimed over HTTP")
		expectTraceOnStream(s, command, 1, tc.parent, tc.state)
	}
}

// callbackReceiver records the trace context of the callback of each task.
type callbackReceiver struct {
	url  string
	seen chan receivedCallback
}

type receivedCallback struct{ taskID, status, failure, parent, state string }

func newCallbackReceiver(t *testing.T) *callbackReceiver {
	t.Helper()
	c := &callbackReceiver{seen: make(chan receivedCallback, 16)}
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var event struct {
			Task  struct{ ID, Status string }
			Error string
		}
		_ = json.Unmarshal(raw, &event)
		c.seen <- receivedCallback{event.Task.ID, event.Task.Status, event.Error, r.Header.Get(headerTraceParent), r.Header.Get(headerTraceState)}
	}))
	t.Cleanup(server.Close)
	c.url = server.URL
	return c
}

// next waits for the callback of the task id.
func (c *callbackReceiver) next(t *testing.T, id string) receivedCallback {
	t.Helper()
	select {
	case got := <-c.seen:
		if got.taskID != id {
			t.Fatalf("callback %+v, want the one of task %s", got, id)
		}
		return got
	case <-time.After(wait.DefaultTimeout):
		t.Fatalf("no callback for task %s", id)
		return receivedCallback{}
	}
}

// traceIntoCallbacks ends a task in each way that calls its webhook. The worker
// calls from a trace of its own, which must not replace the one of the task.
func traceIntoCallbacks(s *suite.Suite) {
	const command = "trace-callbacks"
	hook := newCallbackReceiver(s.T)
	post := func(path string, body map[string]any) {
		s.T.Helper()
		r := s.CallWith(http.MethodPost, path, suite.StaticWorker, body, headerTraceParent, namedTraceParent)
		s.Expect(r, http.StatusOK, "", path)
	}
	for _, tc := range []struct {
		name, failure string
		lease         int
		end           func(id string)
	}{
		{"result", "", 60, func(id string) {
			post("/v1/codeq/tasks/"+id+"/result", map[string]any{"status": "COMPLETED", "result": suite.OkResult})
		}},
		{"batch of results", "", 60, func(id string) {
			post("/v1/codeq/tasks/batch/results", map[string]any{"results": []any{map[string]any{"taskId": id, "status": "COMPLETED", "result": suite.OkResult}}})
		}},
		{"last nack", "boom", 60, func(id string) {
			post("/v1/codeq/tasks/"+id+"/nack", map[string]any{"delaySeconds": 0, "reason": "boom"})
		}},
		{"expired lease", "LEASE_EXPIRED", 1, func(string) {}},
	} {
		r := createTraced(s, "/v1/codeq/tasks", map[string]any{"command": command, "payload": 1, "webhook": hook.url})
		s.Expect(r, http.StatusAccepted, "", "create")
		claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}, "leaseSeconds": tc.lease})
		s.Expect(claimed, http.StatusOK, "", "claim")
		id, _ := claimed.Body["id"].(string)
		tc.end(id)
		if got := hook.next(s.T, id); got.failure != tc.failure || got.parent != spans.TraceParent || got.state != spans.TraceState {
			s.T.Fatalf("%s: callback %+v; want the error %q and the trace context of the create", tc.name, got, tc.failure)
		}
	}
}

// TestTraceContextWithTracingE2E runs the server with tracingEnabled. Its span of
// the create request is then between the producer and the task, unless the create
// names a trace context itself. A create without a trace starts one.
func TestTraceContextWithTracingE2E(t *testing.T) {
	t.Parallel()
	s := suite.With(t, suite.NewCollector(t).Trace)
	const command = "trace-recorded"
	item := map[string]any{"command": command, "payload": 1}

	s.Expect(createTraced(s, "/v1/codeq/tasks", item), http.StatusAccepted, "", "create")
	task := claimOf(s, command)
	parent, _ := task[keyTraceParent].(string)
	if !strings.HasPrefix(parent, "00-"+spans.TraceID+"-") || strings.Contains(parent, spans.SpanID) || task[keyTraceState] != spans.TraceState {
		t.Fatalf("the task keeps %q %v; want the span of the server in the trace of the producer", parent, task[keyTraceState])
	}

	named := maps.Clone(item)
	named[keyTraceParent], named[keyTraceState] = namedTraceParent, namedTraceState
	s.Expect(createTraced(s, "/v1/codeq/tasks", named), http.StatusAccepted, "", "create that names its trace")
	expectTraceOnStream(s, command, 1, namedTraceParent, namedTraceState)

	if ack := s.StreamCreateTask(suite.StaticProducer, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`)}); !ack.GetOk() {
		t.Fatalf("create on the stream: %v", ack)
	}
	started, _ := claimOf(s, command)[keyTraceParent].(string)
	if len(started) != len(spans.TraceParent) || strings.Contains(started, spans.TraceID) {
		t.Fatalf("a create without a trace keeps %q, want a trace of its own", started)
	}
}

// traces has the spans of the server and those of the clients, which run in this process.
type traces struct {
	server  *suite.Collector
	clients *tracetest.InMemoryExporter
}

// spanOf waits for the one span called name in the trace id.
func (r traces) spanOf(t *testing.T, id trace.TraceID, name string) suite.Span {
	t.Helper()
	var found []suite.Span
	wait.Until(t, suite.WakeupTimeout, "the span "+name, func() bool {
		all := r.server.Spans()
		for _, span := range r.clients.GetSpans() {
			all = append(all, suite.Span{Name: span.Name, Context: span.SpanContext, Parent: span.Parent.SpanID()})
		}
		found = slices.DeleteFunc(all, func(span suite.Span) bool { return span.Name != name || span.Context.TraceID() != id })
		return len(found) > 0
	})
	if len(found) != 1 {
		t.Fatalf("%d spans %s in trace %s, want one", len(found), name, id)
	}
	return found[0]
}

// requestBelow waits for the one span that the server has made of an HTTP request below the
// span of its sender. A server that records traces puts it between the producer and the task.
func (r traces) requestBelow(t *testing.T, sender trace.SpanContext) trace.SpanContext {
	t.Helper()
	var found []suite.Span
	wait.Until(t, suite.WakeupTimeout, "the span of the request", func() bool {
		found = slices.DeleteFunc(r.server.Spans(), func(span suite.Span) bool {
			return span.Parent != sender.SpanID() || span.Context.TraceID() != sender.TraceID()
		})
		return len(found) > 0
	})
	if len(found) != 1 {
		t.Fatalf("the server has %d spans below the producer, want one: %+v", len(found), found)
	}
	return found[0].Context
}

// TestOneTraceFromProducerToCallbackE2E: with a tracer provider in the server
// and in the worker, the create, the handler of the Go worker client, the
// submit and the callback are one trace, which the producer started. It holds
// for a create over HTTP and for one of the Go producer client.
func TestOneTraceFromProducerToCallbackE2E(t *testing.T) {
	recorded := traces{server: suite.NewCollector(t), clients: spans.Record(t)} // for the whole process
	s := suite.With(t, recorded.server.Trace)
	const command, overHTTP = "trace-one", "over HTTP"
	labels := map[string]string{"owner": "billing"}
	hook := newCallbackReceiver(t)

	producers, err := producerclient.New(producerclient.Config{Addr: s.ProdAddr, Token: suite.StaticProducer, Insecure: true})
	if err != nil {
		t.Fatalf("producer client: %v", err)
	}
	defer producers.Close()
	workers, err := workerclient.New(workerclient.Config{Addr: s.WorkerAddr, Token: suite.StaticWorker, Insecure: true, Commands: []string{command}})
	if err != nil {
		t.Fatalf("worker client: %v", err)
	}
	defer workers.Close()

	type handled struct {
		task workerclient.Task
		span trace.SpanContext
	}
	seen := make(chan handled, 1)
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = workers.Run(ctx, func(ctx context.Context, task workerclient.Task) workerclient.Result {
			seen <- handled{task, trace.SpanContextFromContext(ctx)}
			return workerclient.Completed(map[string]any{"ok": true})
		})
	}()
	defer func() { stop(); <-ended }()

	for how, create := range map[string]func(parent string) string{
		overHTTP: func(parent string) string {
			r := s.CallWith(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{"command": command, "payload": 1, "webhook": hook.url, "metadata": labels}, headerTraceParent, parent)
			s.Expect(r, http.StatusAccepted, "", "create")
			id, _ := r.Body["id"].(string)
			return id
		},
		"with the Go producer client": func(parent string) string {
			id, err := producers.Produce(ctx, producerclient.CreateRequest{Command: command, Payload: []byte(`1`), Webhook: hook.url, Metadata: labels, TraceParent: parent})
			if err != nil {
				t.Fatalf("produce: %v", err)
			}
			return id
		},
		"in a batch of the Go producer client": func(parent string) string {
			out, err := producers.ProduceBatch(ctx, []producerclient.CreateRequest{{Command: command, Payload: []byte(`1`), Webhook: hook.url, Metadata: labels, TraceParent: parent}})
			if err != nil || len(out) != 1 || out[0].Err != nil {
				t.Fatalf("produce a batch: %+v, %v", out, err)
			}
			return out[0].TaskID
		},
	} {
		t.Run(how, func(t *testing.T) {
			s.T = t
			_, producer := otel.Tracer("test").Start(context.Background(), "producer")
			producer.End()
			id := create(spans.Parent(producer.SpanContext()))

			var got handled
			select {
			case got = <-seen:
			case <-time.After(wait.DefaultTimeout):
				t.Fatal("the handler never ran")
			}
			one, above := producer.SpanContext().TraceID(), producer.SpanContext()
			if how == overHTTP {
				above = recorded.requestBelow(t, above)
			}
			if got.task.ID != id || !maps.Equal(got.task.Metadata, labels) || got.task.TraceParent != spans.Parent(above) {
				t.Fatalf("the handler got %+v; want task %s with its metadata and the trace context %s", got.task, id, spans.Parent(above))
			}
			callback := hook.next(t, id)

			for _, name := range []string{"codeq.task.create", "codeq.task.handle", "codeq.task.submit_result"} {
				if span := recorded.spanOf(t, one, name); span.Parent != above.SpanID() {
					t.Errorf("%s hangs below span %s, want %s", name, span.Parent, above.SpanID())
				}
			}
			if handler := recorded.spanOf(t, one, "codeq.task.handle"); !got.span.Equal(handler.Context) {
				t.Errorf("the handler ran in span %v, want %v", got.span, handler.Context)
			}
			webhook := recorded.spanOf(t, one, "codeq.webhook.task_result")
			if webhook.Parent != recorded.spanOf(t, one, "codeq.task.submit_result").Context.SpanID() || callback.parent != spans.Parent(webhook.Context) {
				t.Errorf("the callback carries %q in span %v; want its own span below the submit", callback.parent, webhook.Context)
			}
		})
	}
}

// TestLeaderForward_LabelsThroughFollower creates tasks through a follower: the
// leader stores the metadata of the body and the trace context of the headers
// or of the body, and every node has them.
func TestLeaderForward_LabelsThroughFollower(t *testing.T) {
	t.Parallel()
	spans.Discard(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(10 * time.Second)
	follower := c.Others(leader)[0]
	labels := map[string]string{"owner": "billing"}
	headers := map[string]string{headerTraceParent: spans.TraceParent, headerTraceState: spans.TraceState}

	for name, tc := range map[string]struct {
		fields        map[string]any
		parent, state string
	}{
		"headers": {nil, spans.TraceParent, spans.TraceState},
		"fields":  {map[string]any{keyTraceParent: namedTraceParent, keyTraceState: namedTraceState}, namedTraceParent, namedTraceState},
	} {
		body := map[string]any{"command": "GENERATE_MASTER", "payload": 1, "metadata": labels}
		maps.Copy(body, tc.fields)
		r := c.Call(follower, http.MethodPost, "/v1/codeq/tasks", "dev-token", body, headers)
		c.Expect(r, http.StatusAccepted, "", "create via follower")
		id, _ := r.Body["id"].(string)
		for i, node := range c.Nodes {
			wait.Until(t, wait.DefaultTimeout, node.ID+" to hold the task with its labels ("+name+")", func() bool {
				task := c.Call(i, http.MethodGet, "/v1/codeq/tasks/"+id, "dev-token", nil, nil).Body
				return maps.Equal(metadataOf(task), labels) && task[keyTraceParent] == tc.parent && task[keyTraceState] == tc.state
			})
		}
		claimed := c.Claim(follower, "dev-token", 0)
		c.Expect(claimed, http.StatusOK, "", "claim via follower")
		if claimed.Body["id"] != id || !maps.Equal(metadataOf(claimed.Body), labels) || claimed.Body[keyTraceParent] != tc.parent {
			t.Fatalf("%s: claimed %s via follower; want task %s with its labels", name, claimed.Raw, id)
		}
	}
	// A listing reads the node that is asked, so a follower filters as well.
	listed := func(value string) int {
		list := c.Call(follower, http.MethodGet, "/v1/codeq/admin/queues/GENERATE_MASTER/tasks?state=inProgress&metadata.owner="+value, "dev-token", nil, nil)
		c.Expect(list, http.StatusOK, "", "list on the follower")
		tasks, _ := list.Body["tasks"].([]any)
		return len(tasks)
	}
	wait.Until(t, wait.DefaultTimeout, "the follower to list both claimed tasks", func() bool { return listed("billing") == 2 })
	if got := listed("shipping"); got != 0 {
		t.Fatalf("the follower lists %d tasks for an owner without any", got)
	}
}
