package tasks

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

const pathBatch = "/v1/codeq/tasks/claim/batch"

func TestTaskMetadataE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	t.Run("round trip over HTTP", func(t *testing.T) { s.T = t; metadataOverHTTP(s) })
	t.Run("round trip over the streams", func(t *testing.T) { s.T = t; metadataOverStreams(s) })
	t.Run("bounds", func(t *testing.T) { s.T = t; metadataBounds(s) })
	t.Run("kept across returns and a requeue", func(t *testing.T) { s.T = t; metadataIsKept(s) })
	t.Run("filter of a listing", func(t *testing.T) { s.T = t; metadataFilter(s) })
}

// metadataOf returns the metadata of a task as an answer shows it.
func metadataOf(task map[string]any) map[string]string {
	raw, _ := task["metadata"].(map[string]any)
	if raw == nil {
		return nil
	}
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		out[key], _ = value.(string)
	}
	return out
}

func expectMetadata(s *suite.Suite, task map[string]any, want map[string]string, label string) {
	s.T.Helper()
	if got := metadataOf(task); !maps.Equal(got, want) || (want == nil) != (task["metadata"] == nil) {
		s.T.Fatalf("%s: metadata %v, want %v (task %v)", label, got, want, task)
	}
}

// createWithMetadata creates a task of command as the static producer.
func createWithMetadata(s *suite.Suite, command string, metadata map[string]string) string {
	s.T.Helper()
	r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{"command": command, "payload": 1, "metadata": metadata})
	s.Expect(r, http.StatusAccepted, "", "create "+command)
	expectMetadata(s, r.Body, metadata, "answer to the create")
	id, _ := r.Body["id"].(string)
	return id
}

func claimOf(s *suite.Suite, command string) map[string]any {
	s.T.Helper()
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}})
	s.Expect(r, http.StatusOK, "", "claim "+command)
	return r.Body
}

func metadataOverHTTP(s *suite.Suite) {
	const command = "meta-http"
	labels := map[string]string{"owner": "billing", "trace.id:x@y+z-1": "any text, ç \"quoted\"", "empty": ""}
	id := createWithMetadata(s, command, labels)
	expectMetadata(s, read(s, id), labels, "read by the producer")
	worker := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, suite.StaticWorker, nil)
	s.Expect(worker, http.StatusOK, "", "read by the worker")
	expectMetadata(s, worker.Body, labels, "read by the worker")
	expectMetadata(s, claimOf(s, command), labels, "claimed")

	other := map[string]string{"owner": "shipping"}
	created := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", suite.StaticProducer, map[string]any{"tasks": []any{
		map[string]any{"command": command, "payload": 1, "metadata": labels},
		map[string]any{"command": command, "payload": 2},
		map[string]any{"command": command, "payload": 3, "metadata": other},
	}})
	s.Expect(created, http.StatusOK, "", "batch create")
	claimed := s.Call(http.MethodPost, pathBatch, suite.StaticWorker, map[string]any{"commands": []string{command}, "count": 3})
	s.Expect(claimed, http.StatusOK, "", "batch claim")
	results, _ := created.Body["results"].([]any)
	tasks, _ := claimed.Body["tasks"].([]any)
	want := []map[string]string{labels, nil, other}
	if len(results) != len(want) || len(tasks) != len(want) {
		s.T.Fatalf("batch create %s, batch claim %s; want 3 tasks in each", created.Raw, claimed.Raw)
	}
	for i := range want {
		result, _ := results[i].(map[string]any)
		task, _ := result["task"].(map[string]any)
		expectMetadata(s, task, want[i], fmt.Sprintf("answer to item %d", i))
		task, _ = tasks[i].(map[string]any)
		expectMetadata(s, task, want[i], fmt.Sprintf("task %d of the batch claim", i))
	}
}

// streamAssignment opens a worker stream as the static worker, asks once for
// count tasks of command and returns the first assignment.
func streamAssignment(s *suite.Suite, command string, count int32) []*workerv1.Task {
	s.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	stream, err := workerv1.NewWorkerStreamClient(s.WorkerStreams()).Stream(ctx)
	if err != nil {
		s.T.Fatalf("worker stream: %v", err)
	}
	for _, ev := range []*workerv1.WorkerEvent{
		{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: suite.StaticWorker}}},
		{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, Count: count}}},
	} {
		if err := stream.Send(ev); err != nil {
			s.T.Fatalf("worker stream send: %v", err)
		}
	}
	for {
		ev, err := stream.Recv()
		if err != nil {
			s.T.Fatalf("worker stream: %v", err)
		}
		switch {
		case ev.GetTask() != nil:
			return []*workerv1.Task{ev.GetTask().GetTask()}
		case ev.GetTaskBatch() != nil:
			return ev.GetTaskBatch().GetTasks()
		case ev.GetReadyRefused() != nil || ev.GetError() != nil:
			s.T.Fatalf("worker stream: %v", ev)
		}
	}
}

func metadataOverStreams(s *suite.Suite) {
	const command = "meta-stream"
	labels := map[string]string{"owner": "billing", "kind": "invoice"}
	create := func() string {
		ack := s.StreamCreateTask(suite.StaticProducer, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`), Metadata: labels})
		if !ack.GetOk() {
			s.T.Fatalf("create on the stream: %v", ack)
		}
		return ack.GetTaskId()
	}
	expectMetadata(s, read(s, create()), labels, "created on the stream, read over HTTP")
	for _, count := range []int32{1, 2} {
		if count > 1 {
			create()
			create()
		}
		tasks := streamAssignment(s, command, count)
		if len(tasks) != int(count) {
			s.T.Fatalf("asked for %d tasks, got %d", count, len(tasks))
		}
		for _, task := range tasks {
			if !maps.Equal(task.GetMetadata(), labels) {
				s.T.Fatalf("task on the worker stream has metadata %v, want %v", task.GetMetadata(), labels)
			}
		}
	}
	// A task without metadata has none on the stream either.
	createWithMetadata(s, command, nil)
	if tasks := streamAssignment(s, command, 1); len(tasks) != 1 || len(tasks[0].GetMetadata()) != 0 {
		s.T.Fatalf("assignment %v, want one task without metadata", tasks)
	}
}

func metadataBounds(s *suite.Suite) {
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
		item := map[string]any{"command": command, "payload": 1, "metadata": metadata}
		single := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, item)
		s.Expect(single, http.StatusBadRequest, "invalid_request", name)
		if text, _ := single.Body["message"].(string); !strings.Contains(text, "'metadata'") {
			s.T.Fatalf("%s: %s; want a message that names the field", name, single.Raw)
		}
		batch := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", suite.StaticProducer, map[string]any{"tasks": []any{item}})
		s.Expect(batch, http.StatusOK, "", name+" in a batch")
		if results, _ := batch.Body["results"].([]any); len(results) != 1 || results[0].(map[string]any)["error"] != "invalid_request" {
			s.T.Fatalf("%s in a batch: %s; want the item refused", name, batch.Raw)
		}
		if ack := s.StreamCreateTask(suite.StaticProducer, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`), Metadata: metadata}); ack.GetOk() || ack.GetRefusal().GetCode() != "invalid_request" || !strings.Contains(ack.GetRefusal().GetMessage(), "'metadata'") {
			s.T.Fatalf("%s on the stream: %v; want invalid_request and the name of the field", name, ack)
		}
	}
	if depth := s.ReadyDepth(suite.StaticProducer, command); depth != 0 {
		s.T.Fatalf("%v refused creates left a task", depth)
	}
	most := map[string]string{strings.Repeat("k", 64): strings.Repeat("v", 256)}
	for i := range 15 {
		most[fmt.Sprintf("key-%d", i)] = ""
	}
	expectMetadata(s, read(s, createWithMetadata(s, command, most)), most, "the most that is allowed")
}

func metadataIsKept(s *suite.Suite) {
	const command = "meta-kept"
	labels := map[string]string{"owner": "billing"}
	id := createWithMetadata(s, command, labels)
	act := func(path, token string, body map[string]any) {
		s.T.Helper()
		s.Expect(s.Call(http.MethodPost, path, token, body), http.StatusOK, "", path)
		expectMetadata(s, read(s, id), labels, "after "+path)
	}
	for _, back := range []struct {
		action string
		body   map[string]any
	}{
		{"nack", map[string]any{"delaySeconds": 0}},
		{"defer", map[string]any{"delaySeconds": 0}},
		{"abandon", nil},
		{"nack", map[string]any{"retryable": false}},
	} {
		expectMetadata(s, claimOf(s, command), labels, "claimed before a "+back.action)
		act("/v1/codeq/tasks/"+id+"/"+back.action, suite.StaticWorker, back.body)
	}
	act(suite.PathAdminTask(id)+"/requeue", suite.StaticProducer, nil)
	expectMetadata(s, claimOf(s, command), labels, "claimed after the requeue")
	act("/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"retryable": false})
	act("/v1/codeq/admin/queues/"+command+"/dlq/requeue", suite.StaticProducer, nil)
	expectMetadata(s, claimOf(s, command), labels, "claimed after the requeue of the queue")
	act("/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": suite.OkResult})
}

// listed follows the pages of a listing of command with query and returns the
// task IDs in order.
func listed(s *suite.Suite, token, command string, query url.Values) []string {
	s.T.Helper()
	ids := []string{}
	for pages := 0; ; pages++ {
		if pages > 50 {
			s.T.Fatal("the listing never ended")
		}
		r := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command+"/tasks?"+query.Encode(), token, nil)
		s.Expect(r, http.StatusOK, "", "list "+query.Encode())
		tasks, _ := r.Body["tasks"].([]any)
		for _, task := range tasks {
			id, _ := task.(map[string]any)["id"].(string)
			ids = append(ids, id)
		}
		next, _ := r.Body["nextCursor"].(string)
		if next == "" {
			return ids
		}
		query.Set("cursor", next)
	}
}

func metadataFilter(s *suite.Suite) {
	const command = "meta-filter"
	invoice := map[string]string{"owner": "billing", "kind": "invoice", "rate": "50%"}
	refund := map[string]string{"owner": "billing", "kind": "refund"}
	var invoices, billing []string
	for range 4 {
		a, b := createWithMetadata(s, command, invoice), createWithMetadata(s, command, refund)
		createWithMetadata(s, command, map[string]string{"owner": "shipping", "kind": "invoice"})
		createWithMetadata(s, command, nil)
		invoices, billing = append(invoices, a), append(billing, a, b)
	}
	// Another tenant has a task with the same metadata in the same queue.
	r := s.Call(http.MethodPost, "/v1/codeq/tasks", s.ProducerToken("tenant-b"), map[string]any{"command": command, "payload": 1, "metadata": invoice})
	s.Expect(r, http.StatusAccepted, "", "create as another tenant")
	theirs, _ := r.Body["id"].(string)

	expect := func(token string, filter url.Values, want []string) {
		s.T.Helper()
		for _, limit := range []string{"1", "3", "100"} {
			query := maps.Clone(filter)
			query.Set("state", "ready")
			query.Set("limit", limit)
			got := listed(s, token, command, query)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				s.T.Fatalf("%v with limit %s lists %v, want %v", filter, limit, got, want)
			}
		}
	}
	expect(suite.StaticProducer, url.Values{"metadata.owner": {"billing"}}, billing)
	expect(suite.StaticProducer, url.Values{"metadata.owner": {"billing"}, "metadata.kind": {"invoice"}}, invoices)
	expect(suite.StaticProducer, url.Values{"metadata.rate": {"50%"}}, invoices)
	expect(suite.StaticProducer, url.Values{"metadata.owner": {"bill"}}, []string{})
	expect(s.AdminToken("tenant-b"), url.Values{"metadata.owner": {"billing"}}, []string{theirs})

	for name, query := range map[string]string{
		"two values for one key": "metadata.owner=billing&metadata.owner=shipping",
		"empty key":              "metadata.=x",
		"key no task can have":   "metadata.an+owner=x",
		"value that is too long": "metadata.owner=" + strings.Repeat("v", 257),
		"value without encoding": "metadata.rate=50%",
	} {
		r := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command+"/tasks?state=ready&"+query, suite.StaticProducer, nil)
		s.Expect(r, http.StatusBadRequest, "invalid_request", name)
	}

	// The filter works on every state: one task moves to the dead letters.
	claimed := claimOf(s, command)
	id, _ := claimed["id"].(string)
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"retryable": false}), http.StatusOK, "", "dead-letter")
	if got := listed(s, suite.StaticProducer, command, url.Values{"state": {"dlq"}, "metadata.kind": {"invoice"}}); len(got) != 1 || got[0] != id {
		s.T.Fatalf("dead letters with kind invoice: %v, want %s", got, id)
	}
	if got := listed(s, suite.StaticProducer, command, url.Values{"state": {"dlq"}, "metadata.kind": {"refund"}}); len(got) != 0 {
		s.T.Fatalf("dead letters with kind refund: %v, want none", got)
	}
}
