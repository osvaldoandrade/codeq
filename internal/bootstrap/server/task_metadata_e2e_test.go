package server

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// ADR 0017 through the production router and both streams: the metadata of a
// task goes in with its create and comes back with every reader and worker.

const (
	keyMetadata = "metadata"
	pathBatch   = pathClaim + "/batch"
)

func TestTaskMetadataE2E(t *testing.T) {
	s := newBindingSuite(t)
	t.Run("round trip over HTTP", func(t *testing.T) { s.t = t; s.metadataOverHTTP() })
	t.Run("round trip over the streams", func(t *testing.T) { s.t = t; s.metadataOverStreams() })
	t.Run("bounds", func(t *testing.T) { s.t = t; s.metadataBounds() })
	t.Run("kept across returns and a requeue", func(t *testing.T) { s.t = t; s.metadataIsKept() })
	t.Run("filter of a listing", func(t *testing.T) { s.t = t; s.metadataFilter() })
}

// metadataOf returns the metadata of a task as an answer shows it.
func metadataOf(task map[string]any) map[string]string {
	raw, _ := task[keyMetadata].(map[string]any)
	if raw == nil {
		return nil
	}
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		out[key], _ = value.(string)
	}
	return out
}

func (s *bindingSuite) expectMetadata(task map[string]any, want map[string]string, label string) {
	s.t.Helper()
	if got := metadataOf(task); !maps.Equal(got, want) || (want == nil) != (task[keyMetadata] == nil) {
		s.t.Fatalf("%s: metadata %v, want %v (task %v)", label, got, want, task)
	}
}

// createWithMetadata creates a task of command as the static producer.
func (s *bindingSuite) createWithMetadata(command string, metadata map[string]string) string {
	s.t.Helper()
	r := s.call(http.MethodPost, pathTasks, staticProducerTok, map[string]any{keyCommand: command, keyPayload: 1, keyMetadata: metadata})
	s.expect(r, http.StatusAccepted, "", "create "+command)
	s.expectMetadata(r.body, metadata, "answer to the create")
	id, _ := r.body[keyID].(string)
	return id
}

func (s *bindingSuite) claimOf(command string) map[string]any {
	s.t.Helper()
	r := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
	s.expect(r, http.StatusOK, "", "claim "+command)
	return r.body
}

func (s *bindingSuite) metadataOverHTTP() {
	const command = "meta-http"
	labels := map[string]string{"owner": "billing", "trace.id:x@y+z-1": "any text, ç \"quoted\"", "empty": ""}
	id := s.createWithMetadata(command, labels)
	s.expectMetadata(s.read(id), labels, "read by the producer")
	worker := s.call(http.MethodGet, pathTasks+"/"+id, staticWorkerTok, nil)
	s.expect(worker, http.StatusOK, "", "read by the worker")
	s.expectMetadata(worker.body, labels, "read by the worker")
	s.expectMetadata(s.claimOf(command), labels, "claimed")

	other := map[string]string{"owner": "shipping"}
	created := s.call(http.MethodPost, pathTasksBatch, staticProducerTok, map[string]any{keyTasks: []any{
		map[string]any{keyCommand: command, keyPayload: 1, keyMetadata: labels},
		map[string]any{keyCommand: command, keyPayload: 2},
		map[string]any{keyCommand: command, keyPayload: 3, keyMetadata: other},
	}})
	s.expect(created, http.StatusOK, "", "batch create")
	claimed := s.call(http.MethodPost, pathBatch, staticWorkerTok, map[string]any{keyCommands: []string{command}, "count": 3})
	s.expect(claimed, http.StatusOK, "", "batch claim")
	results, _ := created.body[keyResults].([]any)
	tasks, _ := claimed.body[keyTasks].([]any)
	want := []map[string]string{labels, nil, other}
	if len(results) != len(want) || len(tasks) != len(want) {
		s.t.Fatalf("batch create %s, batch claim %s; want 3 tasks in each", created.raw, claimed.raw)
	}
	for i := range want {
		result, _ := results[i].(map[string]any)
		task, _ := result[keyTask].(map[string]any)
		s.expectMetadata(task, want[i], fmt.Sprintf("answer to item %d", i))
		task, _ = tasks[i].(map[string]any)
		s.expectMetadata(task, want[i], fmt.Sprintf("task %d of the batch claim", i))
	}
}

// streamAssignment opens a worker stream as the static worker, asks once for
// count tasks of command and returns the first assignment.
func (s *bindingSuite) streamAssignment(command string, count int32) []*workerv1.Task {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	stream, err := workerv1.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatalf("worker stream: %v", err)
	}
	for _, ev := range []*workerv1.WorkerEvent{
		{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: staticWorkerTok}}},
		{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, Count: count}}},
	} {
		if err := stream.Send(ev); err != nil {
			s.t.Fatalf("worker stream send: %v", err)
		}
	}
	for {
		ev, err := stream.Recv()
		if err != nil {
			s.t.Fatalf("worker stream: %v", err)
		}
		switch {
		case ev.GetTask() != nil:
			return []*workerv1.Task{ev.GetTask().GetTask()}
		case ev.GetTaskBatch() != nil:
			return ev.GetTaskBatch().GetTasks()
		case ev.GetReadyRefused() != nil || ev.GetError() != nil:
			s.t.Fatalf("worker stream: %v", ev)
		}
	}
}

func (s *bindingSuite) metadataOverStreams() {
	const command = "meta-stream"
	labels := map[string]string{"owner": "billing", "kind": "invoice"}
	create := func() string {
		ack := s.streamCreateTask(staticProducerTok, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`), Metadata: labels})
		if !ack.GetOk() {
			s.t.Fatalf("create on the stream: %v", ack)
		}
		return ack.GetTaskId()
	}
	s.expectMetadata(s.read(create()), labels, "created on the stream, read over HTTP")
	for _, count := range []int32{1, 2} {
		if count > 1 {
			create()
			create()
		}
		tasks := s.streamAssignment(command, count)
		if len(tasks) != int(count) {
			s.t.Fatalf("asked for %d tasks, got %d", count, len(tasks))
		}
		for _, task := range tasks {
			if !maps.Equal(task.GetMetadata(), labels) {
				s.t.Fatalf("task on the worker stream has metadata %v, want %v", task.GetMetadata(), labels)
			}
		}
	}
	// A task without metadata has none on the stream either.
	s.createWithMetadata(command, nil)
	if tasks := s.streamAssignment(command, 1); len(tasks) != 1 || len(tasks[0].GetMetadata()) != 0 {
		s.t.Fatalf("assignment %v, want one task without metadata", tasks)
	}
}

func (s *bindingSuite) metadataBounds() {
	const command = "meta-bounds"
	tooMany := map[string]string{}
	for i := range 17 {
		tooMany[fmt.Sprintf("key-%d", i)] = "v"
	}
	refused := map[string]map[string]string{
		"17 entries":           tooMany,
		"empty key":            {"": "v"},
		"key of 65 characters": {strings.Repeat("k", 65): "v"},
		"space in a key":       {"an owner": "v"},
		"value of 257 bytes":   {"owner": strings.Repeat("v", 257)},
		"reserved key":         {"codeq.owner": "v"},
	}
	for name, metadata := range refused {
		item := map[string]any{keyCommand: command, keyPayload: 1, keyMetadata: metadata}
		single := s.call(http.MethodPost, pathTasks, staticProducerTok, item)
		s.expect(single, http.StatusBadRequest, "invalid_request", name)
		if text, _ := single.body["message"].(string); !strings.Contains(text, "'metadata'") {
			s.t.Fatalf("%s: %s; want a message that names the field", name, single.raw)
		}
		batch := s.call(http.MethodPost, pathTasksBatch, staticProducerTok, map[string]any{keyTasks: []any{item}})
		s.expect(batch, http.StatusOK, "", name+" in a batch")
		if results, _ := batch.body[keyResults].([]any); len(results) != 1 || results[0].(map[string]any)["error"] != "invalid_request" {
			s.t.Fatalf("%s in a batch: %s; want the item refused", name, batch.raw)
		}
		if ack := s.streamCreateTask(staticProducerTok, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`), Metadata: metadata}); ack.GetOk() || ack.GetRefusal().GetCode() != "invalid_request" || !strings.Contains(ack.GetRefusal().GetMessage(), "'metadata'") {
			s.t.Fatalf("%s on the stream: %v; want invalid_request and the name of the field", name, ack)
		}
	}
	if depth := s.readyDepth(staticProducerTok, command); depth != 0 {
		s.t.Fatalf("%v refused creates left a task", depth)
	}
	most := map[string]string{strings.Repeat("k", 64): strings.Repeat("v", 256)}
	for i := range 15 {
		most[fmt.Sprintf("key-%d", i)] = ""
	}
	s.expectMetadata(s.read(s.createWithMetadata(command, most)), most, "the most that is allowed")
}

func (s *bindingSuite) metadataIsKept() {
	const command = "meta-kept"
	labels := map[string]string{"owner": "billing"}
	id := s.createWithMetadata(command, labels)
	act := func(path, token string, body map[string]any) {
		s.t.Helper()
		s.expect(s.call(http.MethodPost, path, token, body), http.StatusOK, "", path)
		s.expectMetadata(s.read(id), labels, "after "+path)
	}
	for _, back := range []struct {
		action string
		body   map[string]any
	}{
		{"nack", map[string]any{fwdDelay: 0}},
		{"defer", map[string]any{fwdDelay: 0}},
		{"abandon", nil},
		{"nack", map[string]any{"retryable": false}},
	} {
		s.expectMetadata(s.claimOf(command), labels, "claimed before a "+back.action)
		act(pathTasks+"/"+id+"/"+back.action, staticWorkerTok, back.body)
	}
	act(pathAdminTask(id)+"/requeue", staticProducerTok, nil)
	s.expectMetadata(s.claimOf(command), labels, "claimed after the requeue")
	act(pathTasks+"/"+id+"/nack", staticWorkerTok, map[string]any{"retryable": false})
	act(pathAdminQueues+"/"+command+"/dlq/requeue", staticProducerTok, nil)
	s.expectMetadata(s.claimOf(command), labels, "claimed after the requeue of the queue")
	act(pathTasks+"/"+id+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: okResult})
}

// listed follows the pages of a listing of command with query and returns the
// task IDs in order.
func (s *bindingSuite) listed(token, command string, query url.Values) []string {
	s.t.Helper()
	ids := []string{}
	for pages := 0; ; pages++ {
		if pages > 50 {
			s.t.Fatal("the listing never ended")
		}
		r := s.call(http.MethodGet, pathAdminQueues+"/"+command+"/tasks?"+query.Encode(), token, nil)
		s.expect(r, http.StatusOK, "", "list "+query.Encode())
		tasks, _ := r.body[keyTasks].([]any)
		for _, task := range tasks {
			id, _ := task.(map[string]any)[keyID].(string)
			ids = append(ids, id)
		}
		next, _ := r.body["nextCursor"].(string)
		if next == "" {
			return ids
		}
		query.Set("cursor", next)
	}
}

func (s *bindingSuite) metadataFilter() {
	const command = "meta-filter"
	invoice := map[string]string{"owner": "billing", "kind": "invoice", "rate": "50%"}
	refund := map[string]string{"owner": "billing", "kind": "refund"}
	var invoices, billing []string
	for range 4 {
		a, b := s.createWithMetadata(command, invoice), s.createWithMetadata(command, refund)
		s.createWithMetadata(command, map[string]string{"owner": "shipping", "kind": "invoice"})
		s.createWithMetadata(command, nil)
		invoices, billing = append(invoices, a), append(billing, a, b)
	}
	// Another tenant has a task with the same metadata in the same queue.
	r := s.call(http.MethodPost, pathTasks, s.producerToken(isoTenantB), map[string]any{keyCommand: command, keyPayload: 1, keyMetadata: invoice})
	s.expect(r, http.StatusAccepted, "", "create as another tenant")
	theirs, _ := r.body[keyID].(string)

	expect := func(token string, filter url.Values, want []string) {
		s.t.Helper()
		for _, limit := range []string{"1", "3", "100"} {
			query := maps.Clone(filter)
			query.Set("state", "ready")
			query.Set("limit", limit)
			got := s.listed(token, command, query)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				s.t.Fatalf("%v with limit %s lists %v, want %v", filter, limit, got, want)
			}
		}
	}
	expect(staticProducerTok, url.Values{"metadata.owner": {"billing"}}, billing)
	expect(staticProducerTok, url.Values{"metadata.owner": {"billing"}, "metadata.kind": {"invoice"}}, invoices)
	expect(staticProducerTok, url.Values{"metadata.rate": {"50%"}}, invoices)
	expect(staticProducerTok, url.Values{"metadata.owner": {"bill"}}, []string{})
	expect(s.adminToken(isoTenantB), url.Values{"metadata.owner": {"billing"}}, []string{theirs})

	for name, query := range map[string]string{
		"two values for one key": "metadata.owner=billing&metadata.owner=shipping",
		"empty key":              "metadata.=x",
		"key no task can have":   "metadata.an+owner=x",
		"value that is too long": "metadata.owner=" + strings.Repeat("v", 257),
		"value without encoding": "metadata.rate=50%",
	} {
		r := s.call(http.MethodGet, pathAdminQueues+"/"+command+"/tasks?state=ready&"+query, staticProducerTok, nil)
		s.expect(r, http.StatusBadRequest, "invalid_request", name)
	}

	// The filter works on every state: one task moves to the dead letters.
	claimed := s.claimOf(command)
	id, _ := claimed[keyID].(string)
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/nack", staticWorkerTok, map[string]any{"retryable": false}), http.StatusOK, "", "dead-letter")
	if got := s.listed(staticProducerTok, command, url.Values{"state": {"dlq"}, "metadata.kind": {"invoice"}}); len(got) != 1 || got[0] != id {
		s.t.Fatalf("dead letters with kind invoice: %v, want %s", got, id)
	}
	if got := s.listed(staticProducerTok, command, url.Values{"state": {"dlq"}, "metadata.kind": {"refund"}}); len(got) != 0 {
		s.t.Fatalf("dead letters with kind refund: %v, want none", got)
	}
}
