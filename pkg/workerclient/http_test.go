package workerclient

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/scripted"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// overAPI returns the transport of a worker for that server, and the worker.
func overAPI(t *testing.T, cfg Config, f scripted.HTTP) (*overHTTP, *worker) {
	t.Helper()
	cfg.HTTPBaseURL, cfg.HTTPTransport = "http://codeq", f
	w := newWorker(t, cfg)
	r := newRun(t.Context(), w.Client, nil)
	t.Cleanup(r.held.close) // or it would renew the leases of its tasks after the test
	return r.transport.(*overHTTP), w
}

// recorded returns an API that writes down the requests and gives the same answer to all.
func recorded(status int, answer string) (f scripted.HTTP, got *[]string) {
	got = new([]string)
	return func(r *http.Request, body string) (int, string) {
		*got = append(*got, r.Method+" "+r.URL.EscapedPath()+" "+body)
		return status, answer
	}, got
}

func TestEndingsOverHTTP(t *testing.T) {
	for name, c := range map[string]struct {
		result Result
		want   string
	}{
		"completed":                  {Completed(map[string]any{"ok": true}), `result {"status":"COMPLETED","result":{"ok":true}}`},
		"completed without a result": {Completed(nil), `result {"status":"COMPLETED"}`},
		"failed":                     {Failed("no such order"), `result {"status":"FAILED","error":"no such order"}`},
		"failed without a reason":    {Failed(""), `result {"status":"FAILED","error":"the handler gave no reason"}`},
		"failed with a result":       {FailedWith("no", struct{ Line int }{3}), `result {"status":"FAILED","result":{"Line":3},"error":"no"}`},
		"cancelled":                  {Cancelled(), `result {"status":"CANCELLED"}`},
		"nack":                       {Nack(30, "busy"), `nack {"delaySeconds":30,"reason":"busy"}`},
		"nack with backoff":          {NackWithBackoff("busy"), `nack {"delaySeconds":0,"reason":"busy","backoff":true}`},
		"defer":                      {Defer(30, "no room"), `defer {"delaySeconds":30,"reason":"no room"}`},
		"defer without a delay":      {Defer(0, ""), `defer {"delaySeconds":0}`},
	} {
		f, got := recorded(http.StatusOK, `{}`)
		transport, _ := overAPI(t, Config{}, f)
		told, err := c.result.outcome()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := transport.settle(t.Context(), "a/b", told); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if want := []string{"POST /v1/codeq/tasks/a%2Fb/" + c.want}; !slices.Equal(*got, want) {
			t.Errorf("%s: the worker sent %q, want %q", name, *got, want)
		}
	}
}

const claimedTask = `{"id":"t-1","command":"WORK","workerId":"me","attempts":1,"claimedAt":"2026-12-25T10:00:00.5Z","leaseUntil":"2026-12-25T10:00:31Z"}`

// A claim says who the worker is and waits for tasks. A server that answers at once that
// it has no batch does not wait for one, and is asked for a single task.
func TestClaimsOverHTTP(t *testing.T) {
	const (
		one   = `POST /v1/codeq/tasks/claim {"commands":["WORK"],"leaseSeconds":30,"waitSeconds":30}`
		batch = `POST /v1/codeq/tasks/claim/batch {"commands":["WORK"],"leaseSeconds":30,"waitSeconds":30,"count":5}`
	)
	for name, c := range map[string]struct {
		size    int
		answers []string // an empty one is 204
		sent    []string
		ids     []string
	}{
		"one task":                  {1, []string{claimedTask}, []string{one}, []string{"t-1"}},
		"no task":                   {1, []string{""}, []string{one}, nil},
		"a batch":                   {5, []string{`{"tasks":[` + claimedTask + `,{"id":"t-2","workerId":"me"}]}`}, []string{batch}, []string{"t-1", "t-2"}},
		"no batch, and then a task": {5, []string{"", claimedTask}, []string{batch, one}, []string{"t-1"}},
		"an empty batch":            {5, []string{`{"tasks":[]}`, ""}, []string{batch, one}, nil},
		"a batch that broke off": {
			5, []string{`{"tasks":[` + claimedTask + `],"error":"internal","message":"a shard failed"}`}, []string{batch}, []string{"t-1"},
		},
	} {
		var sent []string
		transport, w := overAPI(t, Config{WorkerID: "me", Commands: []string{"WORK"}, LeaseSeconds: 30, BatchSize: c.size}, func(r *http.Request, body string) (int, string) {
			if r.Header.Get("X-Worker-Id") != "me" || r.Header.Get("Authorization") != "Bearer secret" {
				t.Errorf("%s: a claim has the header %v", name, r.Header)
			}
			sent = append(sent, r.Method+" "+r.URL.Path+" "+body)
			answer := c.answers[len(sent)-1]
			if answer == "" {
				return http.StatusNoContent, ""
			}
			return http.StatusOK, answer
		})
		got, err := transport.claim(t.Context())
		var ids []string
		for _, d := range got {
			ids = append(ids, d.task.ID)
		}
		if err != nil || !slices.Equal(ids, c.ids) || !slices.Equal(sent, c.sent) {
			t.Errorf("%s: the worker sent %q and has %q (%v), want %q and %q", name, sent, ids, err, c.sent, c.ids)
		}
		if len(got) > 0 && got[0].lease != 30500*time.Millisecond { // the server rounds the end up
			t.Errorf("%s: the lease lasts %v", name, got[0].lease)
		}
		if w.logged("level=WARN") > 0 {
			t.Errorf("%s: the log has %s", name, &w.log)
		}
	}
}

// One request at a time waits at a server that holds a claim for a batch.
func TestAServerThatWaitsForABatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := map[string]int{}
		over, w := overAPI(t, Config{BatchSize: 5}, func(r *http.Request, _ string) (int, string) {
			requests[r.URL.Path]++
			select {
			case <-time.After(longPoll):
			case <-r.Context().Done():
			}
			return http.StatusNoContent, ""
		})
		w.open = func(*run) transport { return over }
		w.start(t, done)
		after(time.Hour)
		if n := requests["/v1/codeq/tasks/claim/batch"]; n != 121 || len(requests) != 1 {
			t.Errorf("the worker has sent %v in an hour, want a claim for a batch every 30 seconds", requests)
		}
	})
}

// A server before v0.8.0 takes the subject of the token for the worker. The log says so
// once.
func TestAServerThatDoesNotKnowTheWorker(t *testing.T) {
	f, _ := recorded(http.StatusOK, claimedTask)
	transport, w := overAPI(t, Config{WorkerID: "you"}, f)
	for range 3 {
		if got, err := transport.claim(t.Context()); len(got) != 1 || err != nil {
			t.Fatal(got, err)
		}
	}
	if w.logged("does not use the name of this worker") != 1 || w.logged("workerId=you holder=me") != 1 {
		t.Errorf("the log has %s", &w.log)
	}
}

// When the worker stops, a claim that waits for a task ends. One that has just been sent
// may have got a task, so its answer is worth the wait.
func TestAClaimWhenTheWorkerStops(t *testing.T) {
	for name, c := range map[string]struct {
		answers time.Duration // when the server answers
		stops   time.Duration // when the worker stops
		returns time.Duration
		tasks   int
	}{
		"it waits":                     {25 * time.Second, 10 * time.Second, 10 * time.Second, 0},
		"it was just sent":             {300 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond, 1},
		"it was just sent, for nobody": {25 * time.Second, 100 * time.Millisecond, claimTime, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport, _ := overAPI(t, Config{WorkerID: "me"}, func(r *http.Request, _ string) (int, string) {
					select {
					case <-time.After(c.answers):
					case <-r.Context().Done():
					}
					return http.StatusOK, claimedTask
				})
				ctx, cancel := context.WithTimeout(t.Context(), c.stops)
				defer cancel()
				began := time.Now()
				got, _ := transport.claim(ctx)
				if took := time.Since(began); took != c.returns || len(got) != c.tasks {
					t.Errorf("the claim returned %d tasks after %v, want %d after %v", len(got), took, c.tasks, c.returns)
				}
			})
		})
	}
}

// The answers to a heartbeat and to a report of progress say that somebody has asked to
// cancel the task. Why is only in the task.
func TestACancelOverHTTP(t *testing.T) {
	f, got := recorded(http.StatusOK, `{"ok":true,"leaseUntil":"2026-12-25T10:07:01Z","cancelRequested":true,"cancelReason":"withdrawn"}`)
	transport, _ := overAPI(t, Config{}, f)
	if said, err := transport.renew(t.Context(), "a", 60); err != nil || said != (renewal{until: time.Date(2026, 12, 25, 10, 7, 1, 0, time.UTC), asked: true}) {
		t.Errorf("the answer to a heartbeat is %+v (%v)", said, err)
	}
	if asked, err := transport.report(t.Context(), "a", []byte(`{"percent":50}`)); err != nil || !asked {
		t.Errorf("the answer to a report of progress is %v (%v)", asked, err)
	}
	slices.Sort(*got)
	if want := []string{`POST /v1/codeq/tasks/a/heartbeat {"extendSeconds":60}`, `POST /v1/codeq/tasks/a/progress {"progress":{"percent":50}}`}; !slices.Equal(*got, want) {
		t.Errorf("the worker sent %q, want %q", *got, want)
	}
	if why := transport.reason(t.Context(), "a"); why != "withdrawn" {
		t.Errorf("the reason is %q", why)
	}
	for _, broken := range []scripted.HTTP{
		func(*http.Request, string) (int, string) { return http.StatusNotFound, `{"error":"task_not_found"}` },
		func(*http.Request, string) (int, string) { return http.StatusOK, `<html>` },
	} {
		transport, _ := overAPI(t, Config{}, broken)
		if why := transport.reason(t.Context(), "a"); why != "" {
			t.Errorf("the reason of a task that nobody can read is %q", why)
		}
	}
}

// The handler of a cancelled task does not wait for a server that does not say why.
func TestAReasonThatDoesNotCome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport, _ := overAPI(t, Config{}, func(r *http.Request, _ string) (int, string) {
			<-r.Context().Done()
			return 0, ""
		})
		began := time.Now()
		if why := transport.reason(t.Context(), "a"); why != "" || time.Since(began) != reasonTimeout {
			t.Errorf("the reason is %q after %v", why, time.Since(began))
		}
	})
}

// The refusals of the server keep their codes.
func TestARefusalOverHTTP(t *testing.T) {
	transport, _ := overAPI(t, Config{}, func(*http.Request, string) (int, string) {
		return http.StatusConflict, `{"error":"task_not_in_progress","message":"the lease is over"}`
	})
	if _, err := transport.renew(t.Context(), "a", 60); !errors.Is(err, domain.ErrTaskNotInProgress) || !lost(err) {
		t.Errorf("the error is %v", err)
	}
	if _, err := transport.claim(t.Context()); !errors.Is(err, domain.ErrTaskNotInProgress) {
		t.Errorf("the error is %v", err)
	}
}
