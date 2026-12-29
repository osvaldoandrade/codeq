package producerclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/apicodes"
	"github.com/osvaldoandrade/codeq/internal/testutil/scripted"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// onAPI runs a test with a client of that server in virtual time.
func onAPI(t *testing.T, server scripted.HTTP, test func(*testing.T, *Client)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		c, err := New(Config{HTTPBaseURL: "http://one,http://two", HTTPTransport: server, Token: "secret", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		test(t, c)
	})
}

// sent is a request as a test compares it.
func sent(r *http.Request, body string) string {
	return strings.TrimSpace(r.Method + " " + r.URL.RequestURI() + " " + body)
}

// Every code of the server is the error that pkg/domain has for it. A create and a message are
// sent again when something can still come of them, or may have. Only something that may exist
// has an ID.
func TestEveryCode(t *testing.T) {
	passes := []string{"leader_unavailable", "auth_unavailable"}
	unclear := []string{"internal", "outcome_unknown", "leader_forward_timeout", "leader_forward_interrupted", "publish_incomplete"}
	calls := map[string]func(context.Context, *Client) (id string, err error){
		"Produce": func(ctx context.Context, c *Client) (string, error) {
			return c.Produce(ctx, CreateRequest{Command: "WORK"})
		},
		"Publish": func(ctx context.Context, c *Client) (string, error) {
			got, err := c.Publish(ctx, PublishRequest{Topic: "orders"})
			return got.MessageID, err
		},
	}
	for code, want := range apicodes.Errors(t) {
		for name, call := range calls {
			t.Run(name+"/"+code, func(t *testing.T) {
				requests := 0
				check := func(t *testing.T, id string, err error) {
					t.Helper()
					if !errors.Is(err, want) || !strings.Contains(err.Error(), code+": because") {
						t.Errorf("the error is %v", err)
					}
					exists := slices.Contains(unclear, code)
					if (id != "") != exists || errors.Is(err, domain.ErrOutcomeUnknown) != exists {
						t.Errorf("the ID is %q, next to %v", id, err)
					}
					if repeats := exists || slices.Contains(passes, code); (requests > 1) != repeats || errors.Is(err, context.DeadlineExceeded) != repeats {
						t.Errorf("sent %d times: %v", requests, err)
					}
				}
				onAPI(t, func(r *http.Request, body string) (int, string) {
					requests++
					return http.StatusTeapot, fmt.Sprintf(`{"error":%q,"message":"because"}`, code)
				}, func(t *testing.T, c *Client) {
					t.Helper()
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					id, err := call(ctx, c)
					if check(t, id, err); requestOf(err) != scripted.RequestID {
						t.Errorf("the error over HTTP is of the request %q", requestOf(err))
					}
				})
				requests = 0
				onStage(t, 1, 1, func(st *stage) {
					ctx, cancel := context.WithTimeout(st.t.Context(), 5*time.Second)
					defer cancel()
					go func() {
						for s := range st.streams() {
							for event := range s.Got {
								requests++
								s.refuse(event, &domain.Error{Code: code, Message: "because"})
							}
						}
					}()
					id, err := call(ctx, st.Client)
					synctest.Wait()
					if check(st.t, id, err); requestOf(err) != "" {
						t.Errorf("the error over a stream is of the request %q", requestOf(err))
					}
				})
			})
		}
	}
}

// requestOf returns the ID of the request that failed with err.
func requestOf(err error) string {
	var refused *domain.Error
	if !errors.As(err, &refused) {
		return ""
	}
	return refused.RequestID
}

func TestABatchOverHTTP(t *testing.T) {
	var requests []string
	answers := []string{
		`{"results":[{"task":{"id":"a"}},{"error":"leader_unavailable","message":"no leader"},{"error":"queue_full","message":"full"},{"error":"internal","message":"no"}]}`,
		`{"results":[{"task":{"id":"b"}},{"task":{"id":"d"}}]}`,
	}
	onAPI(t, func(r *http.Request, body string) (int, string) {
		requests = append(requests, r.URL.Host+" "+sent(r, body))
		return http.StatusOK, answers[len(requests)-1]
	}, func(t *testing.T, c *Client) {
		t.Helper()
		began := time.Now()
		results, err := c.ProduceBatch(t.Context(), []CreateRequest{
			{Command: "WORK", TaskID: "a"}, {Command: "WORK", TaskID: "b", Priority: 3}, {Command: "WORK", TaskID: "c"}, {Command: "WORK", TaskID: "d"},
		})
		if !errors.Is(err, domain.ErrQueueFull) || err.Error() != "producerclient: 1 of 4 creates failed, first that of request 2: queue_full: full" {
			t.Errorf("the error is %v", err)
		}
		if wait, passes := domain.RetryAfter(err); !passes || wait != 5*time.Second {
			t.Errorf("the client can try again: %v, after %v", passes, wait)
		}
		want := []BatchResult{{TaskID: "a"}, {TaskID: "b"}, {Err: results[2].Err}, {TaskID: "d"}}
		if !slices.Equal(results, want) || !errors.Is(results[2].Err, domain.ErrQueueFull) || requestOf(results[2].Err) != scripted.RequestID {
			t.Errorf("the results are %v, want %v, and the third create failed with the request %q", results, want, requestOf(results[2].Err))
		}
		if took := time.Since(began); took != 0 {
			t.Errorf("the client has waited for %v before it has asked the other node", took)
		}
	})
	if len(requests) != 2 {
		t.Fatalf("the client sent %q", requests)
	}
	first, second := requests[0], requests[1]
	if first[:7] == second[:7] {
		t.Errorf("both requests went to %s", first[:7])
	}
	if want := `POST /v1/codeq/tasks/batch {"tasks":[{"command":"WORK","payload":{},"priority":3,"taskId":"b"},{"command":"WORK","payload":{},"taskId":"d"}]}`; second[len("two "):] != want && second[len("one "):] != want {
		t.Errorf("the second request is %s, want %s", second, want)
	}
}

// An answer that has no task leaves open what became of the create.
func TestAnswersWithoutATask(t *testing.T) {
	one, two := []CreateRequest{{Command: "WORK", TaskID: "a"}}, []CreateRequest{{Command: "WORK", TaskID: "a"}, {Command: "WORK", TaskID: "b"}}
	for name, c := range map[string]struct {
		reqs   []CreateRequest
		answer string
		text   string
	}{
		"a page":             {one, "<html>", "the answer is not the JSON that was expected"},
		"another object":     {one, `{"ok":true}`, "has answered a create without a task"},
		"a page for two":     {two, "<html>", "the answer is not the JSON that was expected"},
		"another one of two": {two, `{"ok":true}`, "has answered 0 of 2 creates"},
		"one of two":         {two, `{"results":[{"task":{"id":"a"}}]}`, "has answered 1 of 2 creates"},
		"nothing for one":    {two, `{"results":[{},{"task":{"id":"b"}}]}`, "has answered a create without a task"},
	} {
		requests := 0
		onAPI(t, func(*http.Request, string) (int, string) {
			requests++
			return http.StatusOK, c.answer
		}, func(t *testing.T, client *Client) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			results, err := client.ProduceBatch(ctx, c.reqs)
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, domain.ErrOutcomeUnknown) || !strings.Contains(err.Error(), c.text) || results[0].TaskID != "a" {
				t.Errorf("%s: ProduceBatch returned %v, %v", name, results, err)
			}
			if requests < 3 {
				t.Errorf("%s: the client has asked %d times", name, requests)
			}
		})
	}
}

func TestReadingATask(t *testing.T) {
	var requests []string
	answer, status := "", http.StatusOK
	onAPI(t, func(r *http.Request, body string) (int, string) {
		requests = append(requests, sent(r, body))
		return status, answer
	}, func(t *testing.T, c *Client) {
		t.Helper()
		answer = `{"id":"a","command":"WORK","status":"PENDING","payload":"{}"}`
		if task, err := c.Get(t.Context(), "a"); err != nil || task.ID != "a" || task.Status != domain.StatusPending {
			t.Errorf("the task is %+v, %v", task, err)
		}

		answer = `{"task":{"id":"a"},"result":{"taskId":"a","status":"COMPLETED","result":{"n":9007199254740993}}}`
		if record, err := c.Result(t.Context(), "a"); err != nil || record.Result["n"] != json.Number("9007199254740993") {
			t.Errorf("the result is %+v, %v", record, err)
		}
		for text, body := range map[string]string{
			"producerclient: the task did not complete: it is FAILED: no such order": `{"result":{"status":"FAILED","error":"no such order","result":{"line":3}}}`,
			"producerclient: the task did not complete: it is CANCELLED":             `{"result":{"status":"CANCELLED"}}`,
		} {
			answer = body
			if record, err := c.Result(t.Context(), "a"); !errors.Is(err, ErrNotCompleted) || err.Error() != text || record == nil || record.Status == "" {
				t.Errorf("the result is %+v, %v", record, err)
			}
		}
		answer = `{}`
		if record, err := c.Result(t.Context(), "a"); err == nil || errors.Is(err, ErrNotCompleted) || record != nil {
			t.Errorf("an answer without a result is %+v, %v", record, err)
		}
		answer, status = `{"error":"not_found","message":"not found"}`, http.StatusNotFound
		if record, err := c.Result(t.Context(), "a"); !errors.Is(err, domain.ErrNotFound) || record != nil {
			t.Errorf("the result of a task that goes on is %+v, %v", record, err)
		}
	})
	if want := "GET /v1/codeq/tasks/a"; requests[0] != want || requests[1] != want+"/result" {
		t.Errorf("the client sent %q", requests)
	}
}

// The server holds a request until the task has finished. The client asks again when that
// takes longer, and waits itself when the server does not.
func TestWaitResult(t *testing.T) {
	const notYet, done = `{"error":"not_found","message":"not found"}`, `{"result":{"taskId":"a","status":"COMPLETED"}}`
	for name, c := range map[string]struct {
		holds, ends time.Duration
		requests    int // at most
	}{
		"a server that waits":         {30 * time.Second, 100 * time.Second, 4},
		"a server that does not wait": {0, 100 * time.Second, 40},
		"a task that has finished":    {30 * time.Second, 0, 1},
	} {
		requests := 0
		onAPI(t, func(r *http.Request, body string) (int, string) {
			requests++
			if got := sent(r, body); got != "GET /v1/codeq/tasks/a/result?waitSeconds=30" {
				t.Errorf("%s: the client sent %s", name, got)
			}
			ends := r.Context().Value(finishes{}).(time.Time)
			select {
			case <-time.After(min(c.holds, time.Until(ends))):
			case <-r.Context().Done():
			}
			if time.Now().Before(ends) {
				return http.StatusNotFound, notYet
			}
			return http.StatusOK, done
		}, func(t *testing.T, client *Client) {
			t.Helper()
			began := time.Now()
			record, err := client.WaitResult(context.WithValue(t.Context(), finishes{}, began.Add(c.ends)), "a")
			if took := time.Since(began); err != nil || record.TaskID != "a" || took < c.ends || took > c.ends+5*time.Second || requests > c.requests {
				t.Errorf("%s: WaitResult returned %+v, %v after %v and %d requests, and the task has ended after %v", name, record, err, took, requests, c.ends)
			}
			ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), finishes{}, time.Now().Add(time.Hour)), 45*time.Second)
			defer cancel()
			if record, err := client.WaitResult(ctx, "a"); record != nil || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrOutcomeUnknown) {
				t.Errorf("%s: WaitResult returned %+v, %v at the end of its context", name, record, err)
			}
			if took := time.Since(began); took > c.ends+50*time.Second {
				t.Errorf("%s: WaitResult goes on until %v", name, took)
			}
		})
	}
}

// finishes is the key of the time when a task has finished.
type finishes struct{}

func TestCancelOverHTTP(t *testing.T) {
	var requests []string
	answers := []string{`{"id":"a","status":"CANCELLED"}`, `<html>`}
	onAPI(t, func(r *http.Request, body string) (int, string) {
		requests = append(requests, sent(r, body))
		return http.StatusOK, answers[len(requests)-1]
	}, func(t *testing.T, c *Client) {
		t.Helper()
		if status, err := c.Cancel(t.Context(), "a", "a <new> order\xff"); status != domain.StatusCancelled || err != nil {
			t.Errorf("Cancel returned %q, %v", status, err)
		}
		if status, err := c.Cancel(t.Context(), "a", ""); status != "" || !errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("Cancel returned %q, %v", status, err)
		}
	})
	if want := []string{`POST /v1/codeq/tasks/a/cancel {"reason":"a <new> order` + "\uFFFD" + `"}`, `POST /v1/codeq/tasks/a/cancel {}`}; !slices.Equal(requests, want) {
		t.Errorf("the client sent %q, want %q", requests, want)
	}
}
