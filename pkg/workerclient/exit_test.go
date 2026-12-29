package workerclient

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// quits is something of the owner of a client that fails its test, as t.Fatal and require
// do: the first time the client calls it, it ends the goroutine that it is called in.
type quits struct{ calls atomic.Int32 }

func (q *quits) now() {
	if q.calls.Add(1) == 1 {
		runtime.Goexit()
	}
}

// RoundTrip makes it a transport, whose requests get no answer.
func (q *quits) RoundTrip(req *http.Request) (*http.Response, error) {
	q.now()
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// quitsAtAWarning is a logger that quits with the first warning.
type quitsAtAWarning struct{ *quits }

func (q quitsAtAWarning) Enabled(context.Context, slog.Level) bool { return true }
func (q quitsAtAWarning) WithAttrs([]slog.Attr) slog.Handler       { return q }
func (q quitsAtAWarning) WithGroup(string) slog.Handler            { return q }
func (q quitsAtAWarning) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		q.now()
	}
	return nil
}

// refuses is a transport without a server behind it.
type refuses struct{}

func (refuses) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}

// running starts Run of a client, and returns what stops it: that says how long Run went
// on after its context had ended, and what it returned. A Run that never returns fails the
// test, in virtual time by itself.
func running(t *testing.T, cfg Config, open func(*Client), h Handler) (stop func() (time.Duration, error)) {
	t.Helper()
	cfg.Insecure = true
	if cfg.TokenSource == nil {
		cfg.Token = "secret"
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if open != nil {
		open(c)
	}
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan error, 1)
	go func() { over <- c.Run(ctx, h) }()
	t.Cleanup(func() {
		cancel()
		_ = c.Close()
	})
	return func() (time.Duration, error) {
		began := time.Now()
		cancel()
		err := <-over
		return time.Since(began), err
	}
}

// Run returns when its context ends, also after something of its owner has ended the
// goroutine of a place while the place claimed: the place is given up, and Run does not
// wait for it.
func TestRunReturnsAfterItsOwnerHasEndedAPlace(t *testing.T) {
	for name, cfg := range map[string]Config{
		"the transport": {HTTPTransport: &quits{}},
		"the token source": {HTTPTransport: &quits{calls: func() (n atomic.Int32) { n.Store(1); return }()}, TokenSource: func(context.Context, string) (string, error) {
			runtime.Goexit()
			return "", nil
		}},
		"the logger": {HTTPTransport: refuses{}, Logger: slog.New(quitsAtAWarning{&quits{}})},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg.HTTPBaseURL, cfg.Commands, cfg.Concurrency = "http://codeq.invalid", []string{"WORK"}, 2
				if cfg.Logger == nil {
					cfg.Logger = slog.New(slog.DiscardHandler)
				}
				stop := running(t, cfg, nil, done)
				time.Sleep(time.Minute) // the place that is left claims, or tries to
				synctest.Wait()
				if took, err := stop(); took > time.Second || err != nil {
					t.Errorf("Run went on for %v and returned %v", took, err)
				}
			})
		})
	}
}

// The logger can end the goroutine of a place between two tasks of a claim as well. What
// the place has claimed and not begun goes back then, and the worker goes on with the
// places that it has left.
func TestALoggerEndsAPlaceThatHasTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b", "c")
		q.batch = 3
		q.refuse = func(op, id string) error {
			if op == "renew" && id == "b" {
				return domain.ErrTaskNotFound
			}
			return nil
		}
		var mu sync.Mutex
		var ran []string
		stop := running(t, Config{HTTPBaseURL: "http://queue", BatchSize: 3, Concurrency: 2, Logger: slog.New(quitsAtAWarning{&quits{}})}, func(c *Client) {
			c.open = func(r *run) transport {
				q.worker = r
				return q
			}
		}, func(_ context.Context, task Task) Result {
			mu.Lock()
			ran = append(ran, task.ID)
			mu.Unlock()
			if task.ID == "a" {
				time.Sleep(30 * time.Second) // b is lost meanwhile, and the place says so in the log
			}
			return Completed(nil)
		})
		after(31 * time.Second)
		if kinds := q.kinds(); kinds["a"] != resultCompleted || kinds["c"] != resultDeferred {
			t.Errorf("the server was told %v, want that a is done and that c goes back", kinds)
		}
		q.add("d")
		after(time.Second)
		mu.Lock()
		handled := slices.Clone(ran)
		mu.Unlock()
		if !slices.Equal(handled, []string{"a", "d"}) {
			t.Errorf("the handler ran for %v, want a and then d, in the place that is left", handled)
		}
		if took, err := stop(); took != 0 || err != nil {
			t.Errorf("Run went on for %v and returned %v", took, err)
		}
	})
}

// On a stream a place reads the answers to its results itself, and says in the log what
// did not end as its handler wanted. A logger that ends the goroutine there leaves no task
// behind: the others of the claim are settled, the Ready of the place is for a place that
// is left, and Run returns.
func TestALoggerEndsAPlaceThatReadsItsAnswers(t *testing.T) {
	for name, onSettled := range map[string]func(Task, error){"without OnSettled": nil, "with OnSettled": func(Task, error) {}} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 1, func(st *stage) {
				t := st.t // that of the stage, whose time is virtual
				stop := running(t, Config{
					Addr: st.Addresses(), DialOptions: []grpc.DialOption{st.Dialer()}, BatchSize: 3, Concurrency: 2,
					Logger: slog.New(quitsAtAWarning{&quits{}}), OnSettled: onSettled,
				}, nil, func(_ context.Context, task Task) Result {
					if task.ID == "a" {
						return Result{} // a mistake, which the log has when the server has answered
					}
					return Completed(nil)
				})
				s := st.node(1).open()
				s.ready(2)
				s.hand("a", "b", "c")
				if ended := s.endings(3); ended["a"] != "nack" || ended["b"] != "COMPLETED" || ended["c"] != "COMPLETED" {
					t.Errorf("the server was told %v", ended)
				}
				// The server has two Readys, and each brings a task to a place that is there.
				for _, id := range []string{"d", "e"} {
					synctest.Wait()
					s.hand(id)
					if ended := s.endings(1); ended[id] != "COMPLETED" {
						t.Errorf("the server was told %v about a task that came later", ended)
					}
				}
				synctest.Wait()
				if took, err := stop(); took > usual.farewell || err != nil {
					t.Errorf("Run went on for %v and returned %v: something of the tasks is left", took, err)
				}
			})
		})
	}
}
