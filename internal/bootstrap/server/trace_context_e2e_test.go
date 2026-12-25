package server

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// ADR 0017 through the production server: a task keeps the trace context of the
// request that created it, and the worker and the callback continue it.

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
	spans.Discard(t)
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.MaxAttemptsDefault = 1 })
	t.Run("from the headers of the create", func(t *testing.T) { s.t = t; s.traceFromHeaders() })
	t.Run("named by the create", func(t *testing.T) { s.t = t; s.traceFromFields() })
	t.Run("on the producer stream", func(t *testing.T) { s.t = t; s.traceOnTheStream() })
	t.Run("into every callback", func(t *testing.T) { s.t = t; s.traceIntoCallbacks() })
}

// expectTrace checks the trace context of a task as an answer shows it. An
// empty one is absent.
func (s *bindingSuite) expectTrace(task map[string]any, parent, state, label string) {
	s.t.Helper()
	for key, want := range map[string]string{keyTraceParent: parent, keyTraceState: state} {
		got, present := task[key]
		if want == "" && present || want != "" && got != want {
			s.t.Fatalf("%s: %s = %v, want %q (task %v)", label, key, got, want, task)
		}
	}
}

// expectTraceOnStream claims the next tasks of command on the worker stream.
func (s *bindingSuite) expectTraceOnStream(command string, count int32, parent, state string) {
	s.t.Helper()
	tasks := s.streamAssignment(command, count)
	if len(tasks) != int(count) {
		s.t.Fatalf("asked the worker stream for %d tasks, got %d", count, len(tasks))
	}
	for _, task := range tasks {
		if task.GetTraceParent() != parent || task.GetTraceState() != state {
			s.t.Fatalf("task on the worker stream has the trace context %q %q, want %q %q", task.GetTraceParent(), task.GetTraceState(), parent, state)
		}
	}
}

// createTraced sends body with the trace context of spans in its headers.
func (s *bindingSuite) createTraced(path string, body any) apiResult {
	s.t.Helper()
	return s.callWith(http.MethodPost, path, staticProducerTok, body, headerTraceParent, spans.TraceParent, headerTraceState, spans.TraceState)
}

func (s *bindingSuite) traceFromHeaders() {
	const command = "trace-headers"
	item := map[string]any{keyCommand: command, keyPayload: 1}
	created := s.createTraced(pathTasks, item)
	s.expect(created, http.StatusAccepted, "", "create")
	s.expectTrace(created.body, spans.TraceParent, spans.TraceState, "answer to the create")
	s.expectTrace(s.claimOf(command), spans.TraceParent, spans.TraceState, "claimed")

	s.expect(s.createTraced(pathTasksBatch, map[string]any{keyTasks: []any{item, item, item, item, item}}), http.StatusOK, "", "batch create")
	claimed := s.call(http.MethodPost, pathBatch, staticWorkerTok, map[string]any{keyCommands: []string{command}, "count": 2})
	s.expect(claimed, http.StatusOK, "", "batch claim")
	tasks, _ := claimed.body[keyTasks].([]any)
	if len(tasks) != 2 {
		s.t.Fatalf("batch claim %s, want 2 tasks", claimed.raw)
	}
	for _, raw := range tasks {
		task, _ := raw.(map[string]any)
		s.expectTrace(task, spans.TraceParent, spans.TraceState, "task of the batch claim")
	}
	s.expectTraceOnStream(command, 1, spans.TraceParent, spans.TraceState)
	s.expectTraceOnStream(command, 2, spans.TraceParent, spans.TraceState)

	// A request without a trace creates a task without one.
	s.createTask(staticProducerTok, command)
	s.expectTrace(s.claimOf(command), "", "", "task without a trace")
	s.createTask(staticProducerTok, command)
	s.expectTraceOnStream(command, 1, "", "")
}

func (s *bindingSuite) traceFromFields() {
	const command = "trace-fields"
	item := func(fields map[string]any) map[string]any {
		body := map[string]any{keyCommand: command, keyPayload: 1}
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
		s.expect(s.createTraced(pathTasks, items[i]), http.StatusAccepted, "", "create")
		s.expectTrace(s.claimOf(command), tc.parent, tc.state, "claimed")
	}
	s.expect(s.createTraced(pathTasksBatch, map[string]any{keyTasks: items}), http.StatusOK, "", "batch create")
	for _, tc := range cases {
		s.expectTrace(s.claimOf(command), tc.parent, tc.state, "created in a batch and claimed")
	}
	// A client that sends no header can name the trace as well.
	s.expect(s.call(http.MethodPost, pathTasks, staticProducerTok, items[0]), http.StatusAccepted, "", "create without headers")
	s.expectTraceOnStream(command, 1, namedTraceParent, namedTraceState)
}

func (s *bindingSuite) traceOnTheStream() {
	const command = "trace-stream"
	for _, tc := range []struct{ sent, sentState, parent, state string }{
		{spans.TraceParent, spans.TraceState, spans.TraceParent, spans.TraceState},
		{spans.TraceParent, "", spans.TraceParent, ""},
		{"", "", "", ""},
		{"garbage", spans.TraceState, "", ""},
	} {
		for range 2 {
			ack := s.streamCreateTask(staticProducerTok, &producerpb.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`), TraceParent: tc.sent, TraceState: tc.sentState})
			if !ack.GetOk() {
				s.t.Fatalf("create with trace_parent %q: %v", tc.sent, ack)
			}
		}
		s.expectTrace(s.claimOf(command), tc.parent, tc.state, "created on the stream, claimed over HTTP")
		s.expectTraceOnStream(command, 1, tc.parent, tc.state)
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
		var body struct{ TaskID, Status, Error string }
		_ = json.Unmarshal(raw, &body)
		c.seen <- receivedCallback{body.TaskID, body.Status, body.Error, r.Header.Get(headerTraceParent), r.Header.Get(headerTraceState)}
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
func (s *bindingSuite) traceIntoCallbacks() {
	const command = "trace-callbacks"
	hook := newCallbackReceiver(s.t)
	post := func(path string, body map[string]any) {
		s.t.Helper()
		r := s.callWith(http.MethodPost, path, staticWorkerTok, body, headerTraceParent, namedTraceParent)
		s.expect(r, http.StatusOK, "", path)
	}
	for _, tc := range []struct {
		name, failure string
		lease         int
		end           func(id string)
	}{
		{"result", "", 60, func(id string) {
			post(pathTasks+"/"+id+"/result", map[string]any{keyStatus: statusCompleted, keyResult: okResult})
		}},
		{"batch of results", "", 60, func(id string) {
			post(pathTasks+"/batch/results", map[string]any{keyResults: []any{map[string]any{fwdTaskID: id, keyStatus: statusCompleted, keyResult: okResult}}})
		}},
		{"last nack", "boom", 60, func(id string) {
			post(pathTasks+"/"+id+"/nack", map[string]any{fwdDelay: 0, keyReason: "boom"})
		}},
		{"expired lease", "LEASE_EXPIRED", 1, func(string) {}},
	} {
		r := s.createTraced(pathTasks, map[string]any{keyCommand: command, keyPayload: 1, keyWebhook: hook.url})
		s.expect(r, http.StatusAccepted, "", "create")
		claimed := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}, "leaseSeconds": tc.lease})
		s.expect(claimed, http.StatusOK, "", "claim")
		id, _ := claimed.body[keyID].(string)
		tc.end(id)
		if got := hook.next(s.t, id); got.failure != tc.failure || got.parent != spans.TraceParent || got.state != spans.TraceState {
			s.t.Fatalf("%s: callback %+v; want the error %q and the trace context of the create", tc.name, got, tc.failure)
		}
	}
}

// TestTraceContextWithTracingE2E runs the server with tracingEnabled. Its span of
// the create request is then between the producer and the task, unless the create
// names a trace context itself. A create without a trace starts one.
func TestTraceContextWithTracingE2E(t *testing.T) {
	spans.Discard(t) // the server replaces the global provider; this puts it back
	// A collector without services refuses every export at once, so the server
	// does not wait for it when it stops.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	collector := grpc.NewServer()
	go func() { _ = collector.Serve(lis) }()
	t.Cleanup(collector.Stop)
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.TracingEnabled, cfg.TracingOtlpEndpoint, cfg.TracingOtlpInsecure = true, lis.Addr().String(), true
	})
	const command = "trace-recorded"
	item := map[string]any{keyCommand: command, keyPayload: 1}

	s.expect(s.createTraced(pathTasks, item), http.StatusAccepted, "", "create")
	task := s.claimOf(command)
	parent, _ := task[keyTraceParent].(string)
	if !strings.HasPrefix(parent, "00-"+spans.TraceID+"-") || strings.Contains(parent, spans.SpanID) || task[keyTraceState] != spans.TraceState {
		t.Fatalf("the task keeps %q %v; want the span of the server in the trace of the producer", parent, task[keyTraceState])
	}

	named := maps.Clone(item)
	named[keyTraceParent], named[keyTraceState] = namedTraceParent, namedTraceState
	s.expect(s.createTraced(pathTasks, named), http.StatusAccepted, "", "create that names its trace")
	s.expectTraceOnStream(command, 1, namedTraceParent, namedTraceState)

	if ack := s.streamCreateTask(staticProducerTok, &producerpb.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`)}); !ack.GetOk() {
		t.Fatalf("create on the stream: %v", ack)
	}
	started, _ := s.claimOf(command)[keyTraceParent].(string)
	if len(started) != len(spans.TraceParent) || strings.Contains(started, spans.TraceID) {
		t.Fatalf("a create without a trace keeps %q, want a trace of its own", started)
	}
}

// spanOf waits for the one recorded span called name in the trace id.
func spanOf(t *testing.T, recorded *tracetest.InMemoryExporter, id trace.TraceID, name string) tracetest.SpanStub {
	t.Helper()
	var found tracetest.SpanStubs
	wait.Until(t, wait.DefaultTimeout, "the span "+name, func() bool {
		found = nil
		for _, span := range recorded.GetSpans() {
			if span.Name == name && span.SpanContext.TraceID() == id {
				found = append(found, span)
			}
		}
		return len(found) > 0
	})
	if len(found) != 1 {
		t.Fatalf("%d spans %s in trace %s, want one", len(found), name, id)
	}
	return found[0]
}

// TestOneTraceFromProducerToCallbackE2E: with a tracer provider in the server
// and in the worker, the create, the handler of the Go worker client, the
// submit and the callback are one trace, which the producer started. It holds
// for a create over HTTP and for one of the Go producer client.
func TestOneTraceFromProducerToCallbackE2E(t *testing.T) {
	recorded := spans.Record(t)
	s := newBindingSuite(t)
	const command = "trace-one"
	labels := map[string]string{"owner": "billing"}
	hook := newCallbackReceiver(t)

	producers, err := producerclient.New(producerclient.Config{Addr: s.prodAddr, Token: staticProducerTok, Insecure: true})
	if err != nil {
		t.Fatalf("producer client: %v", err)
	}
	defer producers.Close()
	workers, err := workerclient.New(workerclient.Config{Addr: s.workerAddr, Token: staticWorkerTok, Insecure: true, Commands: []string{command}})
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
	session, err := producers.Connect(ctx)
	if err != nil {
		t.Fatalf("producer session: %v", err)
	}
	defer session.Close()

	for how, create := range map[string]func(parent string) string{
		"over HTTP": func(parent string) string {
			r := s.callWith(http.MethodPost, pathTasks, staticProducerTok, map[string]any{keyCommand: command, keyPayload: 1, keyWebhook: hook.url, keyMetadata: labels}, headerTraceParent, parent)
			s.expect(r, http.StatusAccepted, "", "create")
			id, _ := r.body[keyID].(string)
			return id
		},
		"with the Go producer client": func(parent string) string {
			id, err := session.Produce(ctx, producerclient.CreateRequest{Command: command, Payload: []byte(`1`), Webhook: hook.url, Metadata: labels, TraceParent: parent})
			if err != nil {
				t.Fatalf("produce: %v", err)
			}
			return id
		},
		"in a batch of the Go producer client": func(parent string) string {
			out, err := session.ProduceBatch(ctx, []producerclient.CreateRequest{{Command: command, Payload: []byte(`1`), Webhook: hook.url, Metadata: labels, TraceParent: parent}})
			if err != nil || len(out) != 1 || out[0].Err != nil {
				t.Fatalf("produce a batch: %+v, %v", out, err)
			}
			return out[0].TaskID
		},
	} {
		t.Run(how, func(t *testing.T) {
			s.t = t
			_, producer := otel.Tracer("test").Start(context.Background(), "producer")
			producer.End()
			id := create(spans.Parent(producer.SpanContext()))

			var got handled
			select {
			case got = <-seen:
			case <-time.After(wait.DefaultTimeout):
				t.Fatal("the handler never ran")
			}
			if got.task.ID != id || !maps.Equal(got.task.Metadata, labels) || got.task.TraceParent != spans.Parent(producer.SpanContext()) {
				t.Fatalf("the handler got %+v; want task %s with its metadata and the trace context of the producer", got.task, id)
			}
			callback := hook.next(t, id)

			one := producer.SpanContext().TraceID()
			for _, name := range []string{"codeq.task.create", "codeq.task.handle", "codeq.task.submit_result"} {
				if span := spanOf(t, recorded, one, name); span.Parent.SpanID() != producer.SpanContext().SpanID() {
					t.Errorf("%s hangs below span %s, want the one of the producer", name, span.Parent.SpanID())
				}
			}
			if handler := spanOf(t, recorded, one, "codeq.task.handle"); !got.span.Equal(handler.SpanContext) {
				t.Errorf("the handler ran in span %v, want %v", got.span, handler.SpanContext)
			}
			webhook := spanOf(t, recorded, one, "codeq.webhook.task_result")
			if webhook.Parent.SpanID() != spanOf(t, recorded, one, "codeq.task.submit_result").SpanContext.SpanID() || callback.parent != spans.Parent(webhook.SpanContext) {
				t.Errorf("the callback carries %q in span %v; want its own span below the submit", callback.parent, webhook.SpanContext)
			}
		})
	}
}

// TestLeaderForward_LabelsThroughFollower creates tasks through a follower: the
// leader stores the metadata of the body and the trace context of the headers
// or of the body, and every node has them.
func TestLeaderForward_LabelsThroughFollower(t *testing.T) {
	spans.Discard(t)
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	leader := c.waitLeaderOfAll(10 * time.Second)
	follower := c.others(leader)[0]
	labels := map[string]string{"owner": "billing"}
	headers := map[string]string{headerTraceParent: spans.TraceParent, headerTraceState: spans.TraceState}

	for name, tc := range map[string]struct {
		fields        map[string]any
		parent, state string
	}{
		"headers": {nil, spans.TraceParent, spans.TraceState},
		"fields":  {map[string]any{keyTraceParent: namedTraceParent, keyTraceState: namedTraceState}, namedTraceParent, namedTraceState},
	} {
		body := map[string]any{keyCommand: fwdCommand, keyPayload: 1, keyMetadata: labels}
		maps.Copy(body, tc.fields)
		r := c.call(follower, http.MethodPost, pathTasks, fwdToken, body, headers)
		c.expect(r, http.StatusAccepted, "", "create via follower")
		id, _ := r.body[keyID].(string)
		for i, node := range c.nodes {
			wait.Until(t, wait.DefaultTimeout, node.id+" to hold the task with its labels ("+name+")", func() bool {
				task := c.call(i, http.MethodGet, pathTasks+"/"+id, fwdToken, nil, nil).body
				return maps.Equal(metadataOf(task), labels) && task[keyTraceParent] == tc.parent && task[keyTraceState] == tc.state
			})
		}
		claimed := c.claim(follower, fwdToken, 0)
		c.expect(claimed, http.StatusOK, "", "claim via follower")
		if claimed.body[keyID] != id || !maps.Equal(metadataOf(claimed.body), labels) || claimed.body[keyTraceParent] != tc.parent {
			t.Fatalf("%s: claimed %s via follower; want task %s with its labels", name, claimed.raw, id)
		}
	}
	// A listing reads the node that is asked, so a follower filters as well.
	listed := func(value string) int {
		list := c.call(follower, http.MethodGet, pathAdminQueues+"/"+fwdCommand+"/tasks?state=inProgress&metadata.owner="+value, fwdToken, nil, nil)
		c.expect(list, http.StatusOK, "", "list on the follower")
		tasks, _ := list.body[keyTasks].([]any)
		return len(tasks)
	}
	wait.Until(t, wait.DefaultTimeout, "the follower to list both claimed tasks", func() bool { return listed("billing") == 2 })
	if got := listed("shipping"); got != 0 {
		t.Fatalf("the follower lists %d tasks for an owner without any", got)
	}
}
