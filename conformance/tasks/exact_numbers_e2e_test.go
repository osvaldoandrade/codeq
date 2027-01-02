package tasks

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// exactResult is exactNumbers as a Go worker has it when it decoded a payload
// with UseNumber.
var exactResult = map[string]any{
	"id": json.Number("9007199254740993"), "order": json.Number("1234567890123456789"),
	"price": json.Number("1.10"), "ratio": json.Number("0.1234567890123456789"),
}

// expectExact checks that text has each number of exactNumbers under its key.
// The fields of an object can be in any order.
func expectExact(t *testing.T, text, label string) {
	t.Helper()
	for _, field := range strings.Split(strings.Trim("{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}", "{}"), ",") {
		if !strings.Contains(text, field) {
			t.Errorf("%s: %s is not in %s", label, field, text)
		}
	}
}

// TestNumbersKeepTheirDigitsE2E: the numbers of a payload reach the worker, and
// the ones of a result reach the producer and the webhook, as they were written.
// It creates tasks alone and in a batch, and finishes them in each of the four
// ways to submit a result.
func TestNumbersKeepTheirDigitsE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	callbacks := make(chan string, 8)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		callbacks <- string(body)
	}))
	t.Cleanup(hook.Close)
	numbers := json.RawMessage("{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}")

	for name, complete := range map[string]func(command string, ids []string){
		"http": func(command string, ids []string) {
			for range ids {
				claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}})
				s.Expect(claimed, http.StatusOK, "", "claim")
				if claimed.Body["payload"] != "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}" {
					t.Errorf("the worker got the payload %v, want %s", claimed.Body["payload"], "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}")
				}
			}
			for _, id := range ids {
				r := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": numbers})
				s.Expect(r, http.StatusOK, "", "result over HTTP")
				expectExact(t, r.Raw, "answer to a result over HTTP")
			}
		},
		"http-batch": func(command string, ids []string) {
			s.ClaimAll(command, len(ids))
			item := func(id string) any {
				return map[string]any{"taskId": id, "status": "COMPLETED", "result": numbers}
			}
			r := s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", suite.StaticWorker, map[string]any{"results": []any{item(ids[0]), item(ids[1])}})
			s.Expect(r, http.StatusOK, "", "batch of results over HTTP")
			expectExact(t, r.Raw, "answer to a batch of results over HTTP")
		},
		"stream": func(command string, ids []string) {
			completeOnStream(s, command, ids, exactResult)
		},
		"stream-batch": func(command string, ids []string) {
			completeInOneMessage(s, command, ids, "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}")
		},
	} {
		command, ids := "exact-"+name, make([]string, 2)
		task := map[string]any{"command": command, "payload": numbers, "webhook": hook.URL}
		alone := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, task)
		s.Expect(alone, http.StatusAccepted, "", "create for "+name)
		ids[0], _ = alone.Body["id"].(string)
		batch := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", suite.StaticProducer, map[string]any{"tasks": []any{task}})
		s.Expect(batch, http.StatusOK, "", "batch create for "+name)
		var created struct {
			Results []struct{ Task struct{ ID string } }
		}
		if err := json.Unmarshal([]byte(batch.Raw), &created); err != nil || len(created.Results) != 1 {
			t.Fatalf("batch create answered %s: %v", batch.Raw, err)
		}
		ids[1] = created.Results[0].Task.ID
		for _, id := range ids {
			if payload := read(s, id)["payload"]; payload != "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}" {
				t.Errorf("%s: the stored payload is %v, want %s", name, payload, "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}")
			}
		}

		complete(command, ids)
		for _, id := range ids {
			r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", suite.StaticProducer, nil)
			s.Expect(r, http.StatusOK, "", name+": read the result")
			_, record, _ := strings.Cut(r.Raw, `"result":`)
			expectExact(t, record, name+": the stored result")
			select {
			case body := <-callbacks:
				expectExact(t, body, name+": the callback")
			case <-time.After(wait.DefaultTimeout):
				t.Fatalf("%s: no callback", name)
			}
		}
	}
}

// TestResultWithANumberNoDoubleHoldsE2E: most JSON decoders fail on 1e400, and
// with it on the whole answer that has it, so such a result is refused. The
// worker keeps the task, and in a batch the other results count.
func TestResultWithANumberNoDoubleHoldsE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	const command = "huge-number"
	huge, fine := json.RawMessage(`{"deep":[{"n":-1e400}]}`), json.RawMessage(`{"n":1e308,"tiny":1e-400}`)
	s.CreateTask(suite.StaticProducer, command)
	s.CreateTask(suite.StaticProducer, command)
	ids := s.ClaimAll(command, 2)

	refused := s.Call(http.MethodPost, "/v1/codeq/tasks/"+ids[0]+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": huge})
	s.Expect(refused, http.StatusBadRequest, "invalid_request", "a result with 1e400")

	item := func(id string, result json.RawMessage) any {
		return map[string]any{"taskId": id, "status": "COMPLETED", "result": result}
	}
	batch := s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", suite.StaticWorker, map[string]any{"results": []any{item(ids[0], huge), item(ids[1], fine)}})
	s.Expect(batch, http.StatusOK, "", "a batch with one such result")
	if first, second := read(s, ids[0])["status"], read(s, ids[1])["status"]; first != "IN_PROGRESS" || second != "COMPLETED" {
		t.Errorf("the tasks are %v and %v after %s; want the refused one in progress and the other one completed", first, second, batch.Raw)
	}
	retried := s.Call(http.MethodPost, "/v1/codeq/tasks/"+ids[0]+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": fine})
	s.Expect(retried, http.StatusOK, "", "the result without 1e400")
}
