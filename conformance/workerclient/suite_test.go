package workerclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/onenode"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// These tests are about what a worker does with a real server, and run with every
// transport. The tests of what it does when
// the server fails are in the package of the client.

// Everything that the server knows about a task and a handler may want to know reaches
// it in the same way.
func TestWhatAHandlerIsTold(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			s.Create("t-1", `,"priority":3,"maxAttempts":4,"maxDeferrals":9,"webhook":"https://example.com/hook","metadata":{"owner":"ws-1"},
			"concurrencyKey":"k","concurrencyLimit":2,"traceParent":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01","traceState":"a=1"`)
			created := s.Task("t-1")
			tasks := make(chan workerclient.Task, 1)
			w := s.work(connect, workerclient.Config{WorkerID: "w-1"}, func(_ context.Context, task workerclient.Task) workerclient.Result {
				tasks <- task
				return workerclient.Completed(map[string]any{"n": 1})
			})
			if err := w.settledAs(t, "t-1"); err != nil {
				t.Fatal(err)
			}
			got := <-tasks
			want := workerclient.Task{
				ID: "t-1", Command: onenode.Command, Payload: []byte(`{"id":"t-1"}`), Priority: 3, Attempts: 1, MaxAttempts: 4, MaxDeferrals: 9,
				TenantID: "dev-tenant", Webhook: "https://example.com/hook", CreatedAt: created.CreatedAt, Metadata: map[string]string{"owner": "ws-1"},
				TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", TraceState: "a=1", ConcurrencyKey: "k", ConcurrencyLimit: 2,
			}
			// The text of a Task leaves out when it was created, which the zone can differ in.
			if text(got) != text(want) || !got.CreatedAt.Equal(want.CreatedAt) {
				t.Errorf("the handler got\n%s, want\n%s", text(got), text(want))
			}
			if task := s.Task("t-1"); task.Status != domain.StatusCompleted || s.result("t-1") != `{"n":1}` {
				t.Errorf("the task ended as %s with %s", task.Status, s.result("t-1"))
			}
		})
	}
}

// Each subscription of a topic has workers of its own, who are told which message a task was.
func TestTheTasksOfAMessage(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			for _, name := range []string{"orders", "orders/subscriptions/billing", "orders/subscriptions/search"} {
				if status := s.Call(http.MethodPut, "/admin/topics/"+name, `{"priorityTiers":[0],"maxAttempts":3,"retentionSeconds":86400}`, nil); status != http.StatusCreated {
					t.Fatalf("put %s: %d", name, status)
				}
			}
			if status := s.Call(http.MethodPost, "/topics/orders/publish", `{"messageId":"order-1","payload":{"total":12}}`, nil); status != http.StatusAccepted {
				t.Fatalf("publish: %d", status)
			}
			for _, subscription := range []string{"billing", "search"} {
				tasks := make(chan workerclient.Task, 1)
				w := s.work(connect, workerclient.Config{Commands: []string{"orders:" + subscription}}, func(_ context.Context, task workerclient.Task) workerclient.Result {
					tasks <- task
					return workerclient.Completed(nil)
				})
				if err := w.settledAs(t, "order-1:"+subscription); err != nil {
					t.Fatal(err)
				}
				if got := <-tasks; got.MessageID != "order-1" || got.Subscription != subscription || got.Command != "orders:"+subscription || string(got.Payload) != `{"total":12}` {
					t.Errorf("the handler of %s got %s", subscription, text(got))
				}
			}
		})
	}
}

func text(t workerclient.Task) string {
	t.CreatedAt = time.Time{}
	out, _ := json.Marshal(t)
	return string(out)
}

// result returns the JSON of the result of a task.
func (s *codeq) result(id string) string {
	s.t.Helper()
	var answer struct {
		Result struct{ Result json.RawMessage }
	}
	s.Call(http.MethodGet, "/tasks/"+id+"/result", "", &answer)
	return string(answer.Result.Result)
}

func TestTheResultsOfAHandler(t *testing.T) {
	results := map[string]struct {
		workerclient.Result
		status              domain.TaskStatus
		err                 string
		attempts, deferrals int
		refused             bool
	}{
		"completed":    {Result: workerclient.Completed(struct{ N int }{7}), status: domain.StatusCompleted, attempts: 1},
		"nothing":      {Result: workerclient.Completed(nil), status: domain.StatusCompleted, attempts: 1},
		"failed":       {Result: workerclient.Failed("wrong input"), status: domain.StatusFailed, err: "wrong input", attempts: 1},
		"failed-with":  {Result: workerclient.FailedWith("wrong input", map[string]any{"line": 3}), status: domain.StatusFailed, err: "wrong input", attempts: 1},
		"nack":         {Result: workerclient.Nack(3600, "later"), status: domain.StatusPending, attempts: 1},
		"backoff":      {Result: workerclient.NackWithBackoff("later"), status: domain.StatusPending, attempts: 1},
		"defer":        {Result: workerclient.Defer(3600, "no room"), status: domain.StatusPending, deferrals: 1},
		"missing":      {status: domain.StatusPending, attempts: 1, refused: true},
		"not-an-objct": {Result: workerclient.Completed([]int{1}), status: domain.StatusFailed, err: "the result was not stored", attempts: 1, refused: true},
		"not-asked":    {Result: workerclient.Cancelled(), status: domain.StatusPending, attempts: 1, refused: true},
	}
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t, func(cfg *node.Settings) { cfg.BackoffBaseSeconds, cfg.BackoffMaxSeconds = 3600, 3600 })
			for id := range results {
				s.Create(id, "")
			}
			w := s.work(connect, workerclient.Config{Concurrency: 4}, func(_ context.Context, task workerclient.Task) workerclient.Result {
				return results[task.ID].Result
			})
			for id, want := range results {
				if err := w.settledAs(t, id); (err != nil) != want.refused {
					t.Errorf("%s: OnSettled was told %v", id, err)
				}
				task := s.Task(id)
				if task.Status != want.status || !strings.HasPrefix(task.Error, want.err) || task.Attempts != want.attempts || task.Deferrals != want.deferrals {
					t.Errorf("%s: the task is %s with the error %q after %d attempts and %d deferrals, want %+v", id, task.Status, task.Error, task.Attempts, task.Deferrals, want)
				}
			}
			for id, want := range map[string]string{"completed": `{"N":7}`, "failed-with": `{"line":3}`} {
				if got := s.result(id); got != want {
					t.Errorf("%s: the result is %s, want %s", id, got, want)
				}
			}
		})
	}
}

// A handler may take as long as it needs: the client keeps the lease, also of the tasks
// that wait in a batch. The default of the server can be the longest lease that it takes.
func TestAHandlerThatTakesLongerThanItsLease(t *testing.T) {
	for name, connect := range transports {
		for _, seconds := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s with %d seconds", name, seconds), func(t *testing.T) {
				t.Parallel()
				keepsItsLeases(t, connect, seconds)
			})
		}
	}
}

func keepsItsLeases(t *testing.T, connect connection, leaseSeconds int) {
	t.Helper()
	s := startServer(t, func(cfg *node.Settings) { cfg.DefaultLeaseSeconds, cfg.Limits.MaxLeaseSeconds = 2, 2 })
	for _, id := range []string{"a", "b"} {
		s.Create(id, "")
	}
	var runs atomic.Int32
	w := s.work(connect, workerclient.Config{LeaseSeconds: leaseSeconds, BatchSize: 2}, func(context.Context, workerclient.Task) workerclient.Result {
		runs.Add(1)
		time.Sleep(3200 * time.Millisecond)
		return workerclient.Completed(nil)
	})
	for _, id := range []string{"a", "b"} {
		if err := w.settledAs(t, id); err != nil {
			t.Errorf("%s: %v", id, err)
		}
		if task := s.Task(id); task.Status != domain.StatusCompleted || task.Attempts != 1 {
			t.Errorf("%s is %s after %d attempts", id, task.Status, task.Attempts)
		}
	}
	if runs.Load() != 2 {
		t.Errorf("the handler ran %d times for two tasks", runs.Load())
	}
}

// A deferred delivery does not count: the task comes again with the same attempt and one
// more deferral, also in a batch with others.
func TestADeferredTaskComesAgain(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, batch := range []int{1, 4} {
				t.Run(fmt.Sprintf("batch size %d", batch), func(t *testing.T) {
					s := startServer(t)
					// The second task makes the first one arrive in a batch.
					s.Create("deferred", `,"priority":5,"maxAttempts":1,"maxDeferrals":9`)
					s.Create("other", "")
					const deferrals = 3
					deliveries := make(chan workerclient.Task, 16)
					w := s.work(connect, workerclient.Config{BatchSize: batch}, func(_ context.Context, task workerclient.Task) workerclient.Result {
						if task.ID != "deferred" {
							return workerclient.Completed(nil)
						}
						deliveries <- task
						if task.Deferrals < deferrals {
							return workerclient.Defer(-1, "no room yet")
						}
						return workerclient.Completed(nil)
					})
					for i := range deferrals + 1 {
						select {
						case task := <-deliveries:
							if task.Attempts != 1 || task.MaxAttempts != 1 || task.Deferrals != i || task.MaxDeferrals != 9 {
								t.Fatalf("delivery %d: %+v; want attempt 1 of 1 and %d deferrals of 9", i+1, task, i)
							}
						case <-time.After(suite.Patience):
							t.Fatalf("delivery %d never came", i+1)
						}
					}
					s.Becomes("deferred", domain.StatusCompleted)
					if err := w.settledAs(t, "other"); err != nil {
						t.Error(err)
					}
				})
			}
		})
	}
}

// The context of a handler ends when somebody cancels its task, with the reason as its
// cause, and Cancelled ends the task. Another task is not touched, also not one of the
// same batch.
func TestAHandlerIsToldOfACancel(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for size, cfg := range map[string]workerclient.Config{"side by side": {Concurrency: 2}, "in one batch": {BatchSize: 4}} {
				t.Run(size, func(t *testing.T) {
					s := startServer(t)
					s.Create("stopped", `,"priority":5`)
					s.Create("other", "")
					started, cause := make(chan struct{}), make(chan error, 1)
					cfg.LeaseSeconds = 1
					w := s.work(connect, cfg, func(ctx context.Context, task workerclient.Task) workerclient.Result {
						if task.ID == "other" {
							time.Sleep(2 * time.Second)
							return workerclient.Completed(nil)
						}
						close(started)
						<-ctx.Done()
						cause <- context.Cause(ctx)
						return workerclient.Cancelled()
					})
					<-started
					if status := s.Call(http.MethodPost, "/tasks/stopped/cancel", `{"reason":"the user closed the export"}`, nil); status != http.StatusOK {
						t.Fatalf("cancel: %d", status)
					}
					if err := <-cause; !errors.Is(err, workerclient.ErrCancelRequested) || !strings.Contains(err.Error(), "the user closed the export") {
						t.Errorf("the context of the handler ended with %v", err)
					}
					for id, want := range map[string]domain.TaskStatus{"stopped": domain.StatusCancelled, "other": domain.StatusCompleted} {
						if err := w.settledAs(t, id); err != nil {
							t.Errorf("%s: %v", id, err)
						}
						if task := s.Task(id); task.Status != want || (want == domain.StatusCancelled) != (task.Error == "the user closed the export") {
							t.Errorf("%s is %s with the error %q, want %s", id, task.Status, task.Error, want)
						}
					}
				})
			}
		})
	}
}

// When the server has another holder for a task, or none, the handler is told, and what
// it returns is dropped.
func TestAHandlerIsToldThatItsLeaseIsLost(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			s.Create("a", `,"runAt":"2020-01-01T00:00:00Z"`)
			started, cause := make(chan struct{}), make(chan error, 1)
			w := s.work(connect, workerclient.Config{LeaseSeconds: 3, WorkerID: "worker-dev"}, func(ctx context.Context, _ workerclient.Task) workerclient.Result {
				close(started)
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return workerclient.Failed("must not count")
			})
			<-started
			// The subject of the token is the name of the worker, so this is the same one.
			if status := s.Call(http.MethodPost, "/tasks/a/result", `{"status":"COMPLETED","result":{"by":"another process"}}`, nil); status != http.StatusOK {
				t.Fatalf("complete the task behind the back of the worker: %d", status)
			}
			if err := <-cause; !errors.Is(err, workerclient.ErrLeaseLost) || !errors.Is(err, domain.ErrTaskNotInProgress) {
				t.Errorf("the context of the handler ended with %v", err)
			}
			if err := w.settledAs(t, "a"); !errors.Is(err, workerclient.ErrLeaseLost) {
				t.Errorf("OnSettled was told %v", err)
			}
			if task := s.Task("a"); task.Status != domain.StatusCompleted {
				t.Errorf("the task is %s: what a worker without a lease returned was stored", task.Status)
			}
		})
	}
}

// Run returns when its handlers have finished, and gives back what they have not.
func TestRunWaitsForItsHandlers(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			for _, id := range []string{"quick", "slow", "stuck"} {
				s.Create(id, "")
			}
			var started sync.WaitGroup
			started.Add(3)
			release := make(chan struct{})
			defer close(release)
			w := s.work(connect, workerclient.Config{Concurrency: 4, DrainTimeout: 2 * time.Second}, func(ctx context.Context, task workerclient.Task) workerclient.Result {
				started.Done()
				switch task.ID {
				case "quick":
					time.Sleep(time.Second)
					return workerclient.Completed(nil)
				case "slow":
					<-ctx.Done()
					return workerclient.Failed(ctx.Err().Error())
				default:
					<-release
					return workerclient.Completed(nil)
				}
			})
			started.Wait()
			began := time.Now()
			if err := w.stop(); err != nil {
				t.Errorf("Run returned %v", err)
			}
			if took := time.Since(began); took < 3*time.Second || took > 6*time.Second {
				t.Errorf("Run went on for %v, want the drain and a second", took)
			}
			if task := s.Task("quick"); task.Status != domain.StatusCompleted || w.settledAs(t, "quick") != nil {
				t.Errorf("the handler had the time to finish, and its task is %s", task.Status)
			}
			for _, id := range []string{"slow", "stuck"} {
				if task := s.Task(id); task.Status != domain.StatusPending || task.Attempts != 0 || task.Deferrals != 1 {
					t.Errorf("%s is %s after %d attempts and %d deferrals, want it back and uncounted", id, task.Status, task.Attempts, task.Deferrals)
				}
			}
			if err := w.settledAs(t, "slow"); !errors.Is(err, context.Canceled) {
				t.Errorf("OnSettled was told %v", err)
			}
		})
	}
}

// A worker that stops leaves nothing behind that is hidden from the others, whatever it
// was doing.
func TestRunStopsAtAnyTime(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			const tasks = 200
			for i := range tasks {
				s.Create(fmt.Sprintf("t-%d", i), "")
			}
			for _, after := range []time.Duration{0, time.Millisecond, 20 * time.Millisecond, 50 * time.Millisecond} {
				w := s.work(connect, workerclient.Config{Concurrency: 8, BatchSize: 3}, func(context.Context, workerclient.Task) workerclient.Result {
					time.Sleep(time.Millisecond)
					return workerclient.Completed(nil)
				})
				time.Sleep(after)
				if err := w.stop(); err != nil {
					t.Errorf("Run returned %v", err)
				}
				for i := range tasks {
					if task := s.Task(fmt.Sprintf("t-%d", i)); task.Status == domain.StatusInProgress {
						t.Errorf("a worker that stopped after %v holds %s still", after, task.ID)
					}
				}
			}
		})
	}
}

func TestProgressReachesTheServer(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			s.Create("a", "")
			reported := make(chan error, 1)
			w := s.work(connect, workerclient.Config{}, func(ctx context.Context, task workerclient.Task) workerclient.Result {
				reported <- errors.Join(task.ReportProgress(ctx, 10), task.ReportProgress(ctx, map[string]int{"percent": 50}))
				return workerclient.Completed(nil)
			})
			if err := <-reported; err != nil {
				t.Error(err)
			}
			if err := w.settledAs(t, "a"); err != nil {
				t.Error(err)
			}
			if got := string(s.Task("a").Progress); got != `{"percent":50}` {
				t.Errorf("the progress is %s", got)
			}
		})
	}
}

func TestRunEndsWhenTheServerRefusesTheClaim(t *testing.T) {
	// withAuth changes the claims of the worker's token.
	withAuth := func(old, replacement string) func(*node.Settings) {
		return func(cfg *node.Settings) {
			cfg.WorkerAuthConfig = json.RawMessage(strings.Replace(string(cfg.WorkerAuthConfig), old, replacement, 1))
		}
	}
	cases := map[string]struct {
		change func(*node.Settings)
		cfg    workerclient.Config
		want   error
		text   string
	}{
		"a token that is not valid": {want: domain.ErrUnauthorized, cfg: workerclient.Config{Token: "definitely-not-the-token"}},
		"a token without the scope": {want: domain.ErrForbidden, change: withAuth(`"codeq:claim",`, ""), text: "codeq:claim"},
		"a token without any scope": {want: domain.ErrForbidden, change: withAuth(`"scopes"`, `"unknown"`)},
		// The scopes of a token without eventTypes decide, so the one that is refused
		// for its eventTypes has a list that names nothing. The token of this server
		// is the producers' too, and the message is about what they read in it.
		"eventTypes that name nothing": {want: domain.ErrForbidden, change: withAuth(`"eventTypes":["*"]`, `"eventTypes":[]`)},
		"no eventTypes and no worker scope": {want: domain.ErrForbidden, text: "the token has no worker scope", change: func(cfg *node.Settings) {
			withAuth(`"eventTypes"`, `"unknown"`)(cfg)
			withAuth(`"scopes"`, `"other"`)(cfg)
		}},
		"a command it does not cover":   {want: domain.ErrEventTypeNotAllowed, cfg: workerclient.Config{Commands: []string{"cf-reserved"}}},
		"a grant that names no command": {want: domain.ErrInvalidRequest, cfg: workerclient.Config{Commands: []string{}}},
		"too many tasks at a time":      {want: domain.ErrInvalidRequest, cfg: workerclient.Config{BatchSize: 1000}, text: "limits.maxClaimBatch"},
		"a lease that is too long":      {want: domain.ErrInvalidRequest, cfg: workerclient.Config{LeaseSeconds: 1 << 30}, text: "leaseSeconds"},
	}
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for name, c := range cases {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					var change []func(*node.Settings)
					if c.change != nil {
						change = append(change, c.change)
					}
					s := startServer(t, change...)
					s.Create("a", "")
					var asked atomic.Int32
					if c.cfg.Token == "" {
						c.cfg.TokenSource = func(context.Context, string) (string, error) {
							asked.Add(1)
							return token, nil
						}
					}
					c.cfg.Concurrency = 3
					w := s.work(connect, c.cfg, func(context.Context, workerclient.Task) workerclient.Result {
						t.Error("the handler ran")
						return workerclient.Completed(nil)
					})
					select {
					case <-w.done:
					case <-time.After(suite.Patience):
						t.Fatal("Run goes on")
					}
					if !errors.Is(w.err, c.want) || !strings.Contains(w.err.Error(), c.text) {
						t.Errorf("Run returned %v, want %v and %q", w.err, c.want, c.text)
					}
					if n := asked.Load(); n > 1 {
						t.Errorf("the source was asked for %d tokens, and another one does not help", n)
					}
				})
			}
		})
	}
}

// Without Commands a worker takes the tasks that its token names.
func TestAWorkerWithoutCommands(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t, func(cfg *node.Settings) {
				cfg.WorkerAuthConfig = json.RawMessage(strings.Replace(string(cfg.WorkerAuthConfig), `"*"`, `"`+onenode.Command+`"`, 1))
			})
			s.Create("a", "")
			w := s.work(connect, workerclient.Config{Commands: []string{}}, func(context.Context, workerclient.Task) workerclient.Result {
				return workerclient.Completed(nil)
			})
			if err := w.settledAs(t, "a"); err != nil {
				t.Error(err)
			}
		})
	}
}

// The scopes of a token without eventTypes make it a worker's. It works on the
// commands that the worker names, and without Commands the server refuses its
// claim: such a token lists none.
func TestAWorkerWhoseTokenHasNoEventTypes(t *testing.T) {
	withoutEventTypes := func(cfg *node.Settings) {
		cfg.WorkerAuthConfig = json.RawMessage(strings.Replace(string(cfg.WorkerAuthConfig), `"eventTypes":["*"],`, "", 1))
	}
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t, withoutEventTypes)
			s.Create("a", "")
			w := s.work(connect, workerclient.Config{}, func(context.Context, workerclient.Task) workerclient.Result {
				return workerclient.Completed(nil)
			})
			if err := w.settledAs(t, "a"); err != nil {
				t.Error(err)
			}
			if task := s.Task("a"); task.Status != domain.StatusCompleted {
				t.Errorf("the task ended as %s", task.Status)
			}

			nameless := s.work(connect, workerclient.Config{Commands: []string{}}, func(context.Context, workerclient.Task) workerclient.Result {
				t.Error("the handler ran")
				return workerclient.Completed(nil)
			})
			select {
			case <-nameless.done:
				if !errors.Is(nameless.err, domain.ErrInvalidRequest) {
					t.Errorf("Run without Commands returned %v, want %v", nameless.err, domain.ErrInvalidRequest)
				}
			case <-time.After(suite.Patience):
				t.Fatal("Run without Commands goes on")
			}
		})
	}
}

// A token can end. The client asks its source for another one and goes on.
func TestATokenThatTheServerRefusesIsReplaced(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			s.Create("a", "")
			var mu sync.Mutex
			var refused []string
			source := func(_ context.Context, old string) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				switch refused = append(refused, old); len(refused) {
				case 1:
					return "expired", nil
				case 2:
					return "", errors.New("the vault is sealed")
				default:
					return token, nil
				}
			}
			w := s.work(connect, workerclient.Config{TokenSource: source}, func(context.Context, workerclient.Task) workerclient.Result {
				return workerclient.Completed(nil)
			})
			if err := w.settledAs(t, "a"); err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if want := []string{"", "expired", "expired"}; !slices.Equal(refused, want) {
				t.Errorf("the source was told %q, want %q", refused, want)
			}
		})
	}
}

// The connections break while handlers run, and nobody can connect for a while. The
// handlers go on, their results are delivered, and nothing runs twice.
func TestTheConnectionBreaksWhileHandlersRun(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			const tasks = 60
			for i := range tasks {
				s.Create(fmt.Sprintf("t-%d", i), "")
			}
			var runs atomic.Int32
			w := s.work(connect, workerclient.Config{Concurrency: 8, LeaseSeconds: 2}, func(context.Context, workerclient.Task) workerclient.Result {
				runs.Add(1)
				time.Sleep(50 * time.Millisecond)
				return workerclient.Completed(nil)
			})
			for _, d := range []time.Duration{0, 200 * time.Millisecond, 0} {
				before := runs.Load()
				wait.Until(t, suite.Patience, "more handlers to run", func() bool { return runs.Load() > before+8 })
				s.Net.Interrupt(d)
			}
			for i := range tasks {
				id := fmt.Sprintf("t-%d", i)
				if task := s.Becomes(id, domain.StatusCompleted); task.Attempts != 1 {
					// The answer to a claim can be lost with its connection. The task then comes
					// again when its lease is over.
					t.Logf("%s was delivered %d times", id, task.Attempts)
				} else if err := w.settledAs(t, id); err != nil {
					t.Errorf("%s: OnSettled was told %v", id, err)
				}
			}
			if n := runs.Load(); n != tasks {
				t.Errorf("the handler ran %d times for %d tasks", n, tasks)
			}
			if err := w.stop(); err != nil {
				t.Errorf("Run returned %v", err)
			}
		})
	}
}

// A server can be replaced while its workers run.
func TestTheServerRestarts(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			s.Create("held", "")
			started, release := make(chan struct{}), make(chan struct{})
			w := s.work(connect, workerclient.Config{Concurrency: 2}, func(_ context.Context, task workerclient.Task) workerclient.Result {
				if task.ID == "held" {
					close(started)
					<-release
				}
				return workerclient.Completed(nil)
			})
			<-started
			s.Stop()
			close(release) // its result has nobody to go to
			time.Sleep(300 * time.Millisecond)
			s.Start()
			s.Create("next", "")
			for _, id := range []string{"held", "next"} {
				if err := w.settledAs(t, id); err != nil {
					t.Errorf("%s: OnSettled was told %v", id, err)
				}
				if task := s.Task(id); task.Status != domain.StatusCompleted || task.Attempts != 1 {
					t.Errorf("%s is %s after %d attempts", id, task.Status, task.Attempts)
				}
			}
		})
	}
}

// Every task runs once, however many handlers and batches there are.
func TestManyTasks(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, batch := range []int{1, 8} {
				t.Run(fmt.Sprintf("batch size %d", batch), func(t *testing.T) {
					s := startServer(t)
					const tasks = 300
					for i := range tasks {
						s.Create(fmt.Sprintf("t-%d", i), "")
					}
					var ran sync.Map
					w := s.work(connect, workerclient.Config{Concurrency: 8, BatchSize: batch}, func(_ context.Context, task workerclient.Task) workerclient.Result {
						if _, again := ran.LoadOrStore(task.ID, true); again {
							t.Errorf("%s ran twice", task.ID)
						}
						return workerclient.Completed(map[string]any{"id": task.ID})
					})
					for i := range tasks {
						id := fmt.Sprintf("t-%d", i)
						if err := w.settledAs(t, id); err != nil {
							t.Errorf("%s: %v", id, err)
						}
					}
					if task := s.Task("t-7"); task.Status != domain.StatusCompleted || s.result("t-7") != `{"id":"t-7"}` {
						t.Errorf("t-7 is %s with %s", task.Status, s.result("t-7"))
					}
				})
			}
		})
	}
}
