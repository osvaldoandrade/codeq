package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// exactNumbers has numbers that a float64 changes: two IDs of 64 bits, a price
// with its last zero, and more digits than a float64 has.
const exactNumbers = `{"id":9007199254740993,"order":1234567890123456789,"price":1.10,"ratio":0.1234567890123456789}`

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
	for _, field := range strings.Split(strings.Trim(exactNumbers, "{}"), ",") {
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
	s := newBindingSuite(t)
	callbacks := make(chan string, 8)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		callbacks <- string(body)
	}))
	t.Cleanup(hook.Close)
	numbers := json.RawMessage(exactNumbers)

	for name, complete := range map[string]func(command string, ids []string){
		"http": func(command string, ids []string) {
			for range ids {
				claimed := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
				s.expect(claimed, http.StatusOK, "", "claim")
				if claimed.body[keyPayload] != exactNumbers {
					t.Errorf("the worker got the payload %v, want %s", claimed.body[keyPayload], exactNumbers)
				}
			}
			for _, id := range ids {
				r := s.call(http.MethodPost, pathTasks+"/"+id+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: numbers})
				s.expect(r, http.StatusOK, "", "result over HTTP")
				expectExact(t, r.raw, "answer to a result over HTTP")
			}
		},
		"http-batch": func(command string, ids []string) {
			s.claimAll(command, len(ids))
			item := func(id string) any {
				return map[string]any{fwdTaskID: id, keyStatus: statusCompleted, keyResult: numbers}
			}
			r := s.call(http.MethodPost, pathTasks+"/batch/results", staticWorkerTok, map[string]any{keyResults: []any{item(ids[0]), item(ids[1])}})
			s.expect(r, http.StatusOK, "", "batch of results over HTTP")
			expectExact(t, r.raw, "answer to a batch of results over HTTP")
		},
		"stream": func(command string, ids []string) {
			if single, batches := s.completeOnStream(command, ids, 1, exactResult); single != 2 || batches != 0 {
				t.Fatalf("the client sent %d results and %d batches, want each result alone", single, batches)
			}
		},
		"stream-batch": func(command string, ids []string) {
			if single, batches := s.completeOnStream(command, ids, 2, exactResult); single != 0 || batches != 1 {
				t.Fatalf("the client sent %d results and %d batches, want one batch", single, batches)
			}
		},
	} {
		command, ids := "exact-"+name, make([]string, 2)
		task := map[string]any{keyCommand: command, keyPayload: numbers, keyWebhook: hook.URL}
		alone := s.call(http.MethodPost, pathTasks, staticProducerTok, task)
		s.expect(alone, http.StatusAccepted, "", "create for "+name)
		ids[0], _ = alone.body[keyID].(string)
		batch := s.call(http.MethodPost, pathTasks+"/batch", staticProducerTok, map[string]any{keyTasks: []any{task}})
		s.expect(batch, http.StatusOK, "", "batch create for "+name)
		var created struct {
			Results []struct{ Task struct{ ID string } }
		}
		if err := json.Unmarshal([]byte(batch.raw), &created); err != nil || len(created.Results) != 1 {
			t.Fatalf("batch create answered %s: %v", batch.raw, err)
		}
		ids[1] = created.Results[0].Task.ID
		for _, id := range ids {
			if payload := s.read(id)[keyPayload]; payload != exactNumbers {
				t.Errorf("%s: the stored payload is %v, want %s", name, payload, exactNumbers)
			}
		}

		complete(command, ids)
		for _, id := range ids {
			r := s.call(http.MethodGet, pathTasks+"/"+id+"/result", staticProducerTok, nil)
			s.expect(r, http.StatusOK, "", name+": read the result")
			_, record, _ := strings.Cut(r.raw, `"result":`)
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
	s := newBindingSuite(t)
	const command = "huge-number"
	huge, fine := json.RawMessage(`{"deep":[{"n":-1e400}]}`), json.RawMessage(`{"n":1e308,"tiny":1e-400}`)
	s.createTask(staticProducerTok, command)
	s.createTask(staticProducerTok, command)
	ids := s.claimAll(command, 2)

	refused := s.call(http.MethodPost, pathTasks+"/"+ids[0]+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: huge})
	s.expect(refused, http.StatusBadRequest, "invalid_request", "a result with 1e400")

	item := func(id string, result json.RawMessage) any {
		return map[string]any{fwdTaskID: id, keyStatus: statusCompleted, keyResult: result}
	}
	batch := s.call(http.MethodPost, pathTasks+"/batch/results", staticWorkerTok, map[string]any{keyResults: []any{item(ids[0], huge), item(ids[1], fine)}})
	s.expect(batch, http.StatusOK, "", "a batch with one such result")
	if first, second := s.read(ids[0])[keyStatus], s.read(ids[1])[keyStatus]; first != "IN_PROGRESS" || second != statusCompleted {
		t.Errorf("the tasks are %v and %v after %s; want the refused one in progress and the other one completed", first, second, batch.raw)
	}
	retried := s.call(http.MethodPost, pathTasks+"/"+ids[0]+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: fine})
	s.expect(retried, http.StatusOK, "", "the result without 1e400")
}
