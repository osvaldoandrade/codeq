package workerclient

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// queue is a server in miniature, with the rules that the real one has for leases. It
// is the transport of a run, and a test can make each of its requests fail.
type queue struct {
	worker *run
	lease  time.Duration
	most   time.Duration // that a renewal brings; 0 for as much as the worker asks for
	batch  int
	left   time.Duration // from each claim to the deadline of the task; 0 for none

	mu      sync.Mutex
	waiting []Task
	arrived chan struct{} // closed when a task has come
	held    map[string]time.Time
	tasks   map[string]Task
	cancels map[string]string // the reasons, by task ID
	told    []telling
	renewed []time.Time
	values  []string // of the progress
	claims  int
	closed  bool

	// refuse returns the answer to a request that is not applied, or nil.
	refuse func(op, taskID string) error
	// lose returns the error with which the connection breaks after a request was
	// applied, or nil.
	lose func(op, taskID string) error
}

// telling is what the server was told about a task.
type telling struct {
	id string
	outcome
}

func newQueue(tasks ...string) *queue {
	q := &queue{
		lease: time.Minute, batch: 1, arrived: make(chan struct{}),
		held: map[string]time.Time{}, tasks: map[string]Task{}, cancels: map[string]string{},
	}
	for _, id := range tasks {
		q.add(id)
	}
	return q
}

func (q *queue) add(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.put(Task{ID: id, Command: "WORK"})
}

func (q *queue) put(t Task) {
	q.waiting = append(q.waiting, t)
	close(q.arrived)
	q.arrived = make(chan struct{})
}

// sweep gives the tasks back whose lease has ended, and forgets those past their deadline.
func (q *queue) sweep() {
	for id, until := range q.held {
		if !time.Now().After(until) {
			continue
		}
		delete(q.held, id)
		if t := q.tasks[id]; !isPast(t.ExpiresAt) {
			q.put(t)
		}
	}
}

// isPast reports whether a task has reached this deadline, if it has one.
func isPast(deadline *time.Time) bool { return deadline != nil && !time.Now().Before(*deadline) }

func answer(hook func(op, taskID string) error, op, taskID string) error {
	if hook == nil {
		return nil
	}
	return hook(op, taskID)
}

func (q *queue) claim(ctx context.Context) ([]*holding, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.claims++
	held := time.NewTimer(longPoll)
	defer held.Stop()
	for {
		if err := answer(q.refuse, "claim", ""); err != nil {
			return nil, err
		}
		if q.sweep(); len(q.waiting) > 0 {
			return q.worker.take(q.handOut()), nil
		}
		arrived := q.arrived
		q.mu.Unlock()
		over := false
		select {
		case <-arrived:
		case <-time.After(time.Second): // for sweep
		case <-ctx.Done():
			over = true
		case <-held.C:
			over = true
		}
		q.mu.Lock()
		if over {
			return nil, nil
		}
	}
}

func (q *queue) handOut() []delivery {
	n := min(q.batch, len(q.waiting))
	got := make([]delivery, n)
	for i, t := range q.waiting[:n] {
		t.Attempts++
		if q.left > 0 {
			deadline := time.Now().Add(q.left)
			t.ExpiresAt = &deadline
		}
		q.tasks[t.ID], q.held[t.ID] = t, leaseOf(t, q.lease)
		got[i] = deliveryOf(t, time.Now(), q.held[t.ID])
	}
	q.waiting = slices.Clone(q.waiting[n:])
	return got
}

// leaseOf returns the end of a lease that begins now. It is not past the deadline of the
// task.
func leaseOf(t Task, lease time.Duration) time.Time {
	until := time.Now().Add(lease)
	if t.ExpiresAt != nil && t.ExpiresAt.Before(until) {
		return *t.ExpiresAt
	}
	return until
}

// apply does what a request about a task that the worker holds asks for.
func (q *queue) apply(op, taskID string, do func() error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := answer(q.refuse, op, taskID); err != nil {
		return err
	}
	q.sweep()
	if _, holds := q.held[taskID]; !holds {
		if isPast(q.tasks[taskID].ExpiresAt) {
			return domain.ErrTaskNotFound
		}
		return domain.ErrTaskNotInProgress
	}
	if err := do(); err != nil {
		return err
	}
	return answer(q.lose, op, taskID)
}

func (q *queue) askedToCancel(taskID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, asked := q.cancels[taskID]
	return asked
}

func (q *queue) renew(_ context.Context, taskID string, seconds int) (renewal, error) {
	lease := time.Duration(seconds) * time.Second
	if seconds == 0 {
		lease = q.lease
	}
	if q.most > 0 {
		lease = min(lease, q.most)
	}
	var until time.Time
	err := q.apply("renew", taskID, func() error {
		until = leaseOf(q.tasks[taskID], lease)
		q.held[taskID] = until
		q.renewed = append(q.renewed, time.Now())
		return nil
	})
	if err != nil {
		return renewal{}, err
	}
	return renewal{until: until, asked: q.askedToCancel(taskID)}, nil
}

func (q *queue) report(_ context.Context, taskID string, value []byte) (bool, error) {
	err := q.apply("report", taskID, func() error {
		q.values = append(q.values, string(value))
		return nil
	})
	return err == nil && q.askedToCancel(taskID), err
}

func (q *queue) settle(_ context.Context, taskID string, o outcome) error {
	return q.apply("settle", taskID, func() error {
		if _, asked := q.cancels[taskID]; o.kind == resultCancelled && !asked {
			return domain.ErrCancelNotRequested
		}
		q.told = append(q.told, telling{taskID, o})
		delete(q.held, taskID)
		return nil
	})
}

func (q *queue) reason(_ context.Context, taskID string) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.cancels[taskID]
}

func (q *queue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
}

// tellings returns what the server was told, and the IDs of the tasks that it was told
// something about.
func (q *queue) tellings() []telling {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.told)
}

// kinds returns how the tasks ended, by their IDs.
func (q *queue) kinds() map[string]resultKind {
	kinds := map[string]resultKind{}
	for _, told := range q.tellings() {
		kinds[told.id] = told.kind
	}
	return kinds
}

// only returns what the server was told about the only task, once.
func (q *queue) only(t *testing.T) outcome {
	t.Helper()
	told := q.tellings()
	if len(told) != 1 {
		t.Fatalf("the server was told %+v, want one ending", told)
	}
	return told[0].outcome
}

// fails returns a hook with which the requests op fail with err for the time d from
// now on, and all requests when op is empty.
func fails(op string, err error, d time.Duration) func(string, string) error {
	until := time.Now().Add(d)
	return func(got, _ string) error {
		if (got == op || op == "") && time.Now().Before(until) {
			return err
		}
		return nil
	}
}

var (
	errUnsent  = &remote.Failure{Err: errors.New("connection refused")}
	errUnclear = &remote.Failure{Sent: true, Err: errors.New("connection reset")}
)

// worker is a client that runs against a queue.
type worker struct {
	*Client
	cancel context.CancelFunc
	// over is closed when Run has returned err.
	over chan struct{}
	err  error

	mu      sync.Mutex
	log     bytes.Buffer
	settled []settled
}

// settled is a call of Config.OnSettled.
type settled struct {
	id  string
	err error
}

func (w *worker) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.log.Write(p)
}

// logged returns how often the log has text.
func (w *worker) logged(text string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Count(w.log.String(), text)
}

// ends returns the calls of OnSettled.
func (w *worker) ends() []settled {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.settled)
}

// onlyEnd returns the error of the only call of OnSettled.
func (w *worker) onlyEnd(t *testing.T) error {
	t.Helper()
	ends := w.ends()
	if len(ends) != 1 {
		t.Fatalf("OnSettled was called for %v, want one call", ends)
	}
	return ends[0].err
}

// stop ends the context of Run and returns how long Run went on and its error.
func (w *worker) stop() (time.Duration, error) {
	began := time.Now()
	w.cancel()
	<-w.over
	return time.Since(began), w.err
}

// newWorker returns a client that keeps its log and the calls of OnSettled.
func newWorker(t *testing.T, cfg Config) *worker {
	t.Helper()
	w := &worker{over: make(chan struct{})}
	cfg.Insecure = true
	if cfg.TokenSource == nil {
		cfg.Token = "secret"
	}
	cfg.Logger = slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if cfg.OnSettled == nil {
		cfg.OnSettled = func(t Task, err error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.settled = append(w.settled, settled{t.ID, err})
		}
	}
	var err error
	if w.Client, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	return w
}

// start runs the worker until the end of the test.
func (w *worker) start(t *testing.T, h Handler) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	w.cancel = cancel
	go func() {
		defer close(w.over)
		w.err = w.Run(ctx, h)
	}()
	t.Cleanup(func() {
		_, _ = w.stop()
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	})
}

// client returns a client whose transport is q.
func (q *queue) client(t *testing.T, cfg Config) *worker {
	t.Helper()
	cfg.HTTPBaseURL = "http://queue"
	w := newWorker(t, cfg)
	w.open = func(r *run) transport {
		q.worker = r
		return q
	}
	return w
}

// run starts a worker and stops it at the end of the test.
func (q *queue) run(t *testing.T, cfg Config, h Handler) *worker {
	t.Helper()
	w := q.client(t, cfg)
	t.Cleanup(func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if !q.closed {
			t.Error("the transport is still open")
		}
	})
	w.start(t, h)
	return w
}

// after lets d pass, and then everything that can go on without more time.
func after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// takes returns a handler that needs d for a task, and returns res. It does not look at
// its context.
func takes(d time.Duration, res Result) Handler {
	return func(context.Context, Task) Result {
		time.Sleep(d)
		return res
	}
}

// obeys returns a handler that needs d, unless its context ends before that. Then it
// keeps the cause and returns stopped.
func obeys(d time.Duration, stopped Result, cause *error) Handler {
	return func(ctx context.Context, _ Task) Result {
		select {
		case <-time.After(d):
			return Completed(nil)
		case <-ctx.Done():
			*cause = context.Cause(ctx)
			return stopped
		}
	}
}
