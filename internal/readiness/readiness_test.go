package readiness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

var errStorageDown = errors.New("open /var/lib/codeq/pebble/000042.sst: input/output error")

func passing(name string) Check {
	return Check{Name: name, Run: func(context.Context) error { return nil }}
}

func failing(name string, err error) Check {
	return Check{Name: name, Run: func(context.Context) error { return err }}
}

// patient returns a state whose timeout never ends a test: a test that is
// not about the timeout must not depend on how fast its machine is.
func patient(logger *slog.Logger, checks ...Check) *State {
	state := New(logger, checks...)
	state.timeout = time.Hour
	return state
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// logBuffer collects log lines. The line for a timeout is written by a
// timer, so the buffer is read while it may be written.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := strings.TrimSpace(b.buf.String())
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func (b *logBuffer) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(b, nil)) }

func TestNodeIsReadyWhileEveryCheckPasses(t *testing.T) {
	t.Parallel()
	state := patient(quiet(), passing("storage"), passing("raft"))

	report := state.Probe(t.Context())

	want := []Result{{Name: "storage", Status: StatusOK}, {Name: "raft", Status: StatusOK}}
	if !report.Ready() || report.Status != StatusOK || !slices.Equal(report.Checks, want) {
		t.Fatalf("report = %+v, want ready with %+v in registration order", report, want)
	}
}

func TestNodeWithoutChecksIsReady(t *testing.T) {
	t.Parallel()
	report := New(nil).Probe(t.Context())
	if !report.Ready() || len(report.Checks) != 0 {
		t.Fatalf("report = %+v, want ready with no checks", report)
	}
	if raw, _ := json.Marshal(report); string(raw) != `{"status":"ok"}` {
		t.Fatalf("body = %s", raw)
	}
}

// The report is served unauthenticated: it names the check that failed and
// keeps the error, which can hold a path or an address, out of the body.
func TestFailedCheckMakesTheNodeUnavailableWithoutLeakingTheError(t *testing.T) {
	t.Parallel()
	state := patient(quiet(), failing("storage", errStorageDown), passing("raft"))

	report := state.Probe(t.Context())

	if report.Ready() || report.Status != StatusUnavailable {
		t.Fatalf("report = %+v, want unavailable", report)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"status":"unavailable","checks":[{"name":"storage","status":"failed"},{"name":"raft","status":"ok"}]}`
	if string(raw) != want {
		t.Fatalf("body = %s, want %s", raw, want)
	}
}

// A check that is Public says why it failed. A panic is never part of an answer.
func TestAPublicCheckSaysWhyItFailed(t *testing.T) {
	t.Parallel()
	public := func(name string, run func(context.Context) error) Check {
		return Check{Name: name, Run: run, Public: true}
	}
	state := patient(quiet(),
		public("membership", func(context.Context) error { return errors.New("n3 has not answered") }),
		public("raft", func(context.Context) error { panic(errStorageDown) }),
		public("storage", func(context.Context) error { return nil }))

	raw, err := json.Marshal(state.Probe(t.Context()))
	const want = `{"status":"unavailable","checks":[{"name":"membership","status":"failed","reason":"n3 has not answered"},{"name":"raft","status":"failed"},{"name":"storage","status":"ok"}]}`
	if err != nil || string(raw) != want {
		t.Fatalf("body = %s, %v, want %s", raw, err, want)
	}
}

func TestDrainingNodeIsNotReadyAndRunsNoCheck(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	state := patient(quiet(), Check{Name: "storage", Run: func(context.Context) error {
		runs.Add(1)
		return nil
	}})

	state.SetDraining(true)
	report := state.Probe(t.Context())
	if report.Ready() || report.Status != StatusDraining || len(report.Checks) != 0 {
		t.Fatalf("draining report = %+v", report)
	}
	if raw, _ := json.Marshal(report); string(raw) != `{"status":"draining"}` {
		t.Fatalf("draining body = %s", raw)
	}
	if got := runs.Load(); got != 0 {
		t.Fatalf("a draining node ran its checks %d times", got)
	}

	state.SetDraining(false)
	if report := state.Probe(t.Context()); !report.Ready() {
		t.Fatalf("report after draining ended = %+v, want ready", report)
	}
}

// A probe that began before the drain must not answer ready after it.
func TestDrainThatBeginsDuringAProbeWins(t *testing.T) {
	t.Parallel()
	started, release := make(chan struct{}), make(chan struct{})
	state := patient(quiet(), Check{Name: "storage", Run: func(context.Context) error {
		close(started)
		<-release
		return nil
	}})

	reports := make(chan Report, 1)
	go func() { reports <- state.Probe(context.Background()) }()
	<-started
	state.SetDraining(true)
	close(release)

	if report := <-reports; report.Status != StatusDraining {
		t.Fatalf("report = %+v, want draining", report)
	}
}

// hungCheck blocks until release is closed and counts how often it ran.
type hungCheck struct {
	runs    atomic.Int32
	release chan struct{}
}

func newHungCheck() *hungCheck {
	return &hungCheck{release: make(chan struct{})}
}

func (h *hungCheck) check(name string) Check {
	return Check{Name: name, Run: func(context.Context) error {
		h.runs.Add(1)
		<-h.release
		return nil
	}}
}

func TestHungCheckIsReportedAsTimeoutAndStartedOnce(t *testing.T) {
	t.Parallel()
	var raftDown atomic.Bool
	hung := newHungCheck()
	state := New(quiet(), hung.check("storage"), Check{Name: "raft", Run: func(context.Context) error {
		if raftDown.Load() {
			return errors.New("no leader known")
		}
		return nil
	}})
	state.timeout = 20 * time.Millisecond
	probesUntil := func(what string, want ...Result) {
		t.Helper()
		wait.Until(t, wait.DefaultTimeout, what, func() bool {
			return slices.Equal(state.Probe(context.Background()).Checks, want)
		})
	}

	// Every probe answers although the check never returns.
	const probes = 8
	var wg sync.WaitGroup
	reports := make([]Report, probes)
	for i := range probes {
		wg.Go(func() { reports[i] = state.Probe(context.Background()) })
	}
	wg.Wait()
	for _, report := range reports {
		if report.Ready() || report.Status != StatusUnavailable || report.Checks[0] != (Result{Name: "storage", Status: StatusTimeout}) {
			t.Fatalf("report = %+v, want unavailable with the hung check as timeout", report)
		}
	}

	// The check beside the hung one is still run for every probe.
	probesUntil("the other check to pass", Result{Name: "storage", Status: StatusTimeout}, Result{Name: "raft", Status: StatusOK})
	raftDown.Store(true)
	probesUntil("the other check to fail", Result{Name: "storage", Status: StatusTimeout}, Result{Name: "raft", Status: StatusFailed})
	raftDown.Store(false)
	if got := hung.runs.Load(); got > 1 {
		t.Fatalf("the hung check was started %d times: probes must share its run", got)
	}

	// Once the hung check returns, a later probe runs it again and passes.
	close(hung.release)
	wait.Until(t, wait.DefaultTimeout, "a fresh run after the hung check returned", func() bool {
		return state.Probe(context.Background()).Ready() && hung.runs.Load() >= 2
	})
}

// A check that takes longer than the timeout has not passed. A probe that
// joins the run late, and is still waiting when the check returns without an
// error, must be told the same as the probe that started it.
func TestRunThatOutlivesTheTimeoutHasNotPassed(t *testing.T) {
	t.Parallel()
	var logs logBuffer
	hung := newHungCheck()
	state := New(logs.logger(), hung.check("storage"))
	state.timeout = 20 * time.Millisecond

	if report := state.Probe(context.Background()); report.Checks[0].Status != StatusTimeout {
		t.Fatalf("report of the probe that started the run = %+v, want timeout", report)
	}
	wait.Until(t, wait.DefaultTimeout, "the run to be logged as overdue", func() bool {
		return len(logs.lines()) == 1
	})
	if line := logs.lines()[0]; !strings.Contains(line, `"msg":"readiness check timed out"`) ||
		!strings.Contains(line, `"check":"storage"`) || !strings.Contains(line, `"timeout":"20ms"`) {
		t.Fatalf("log = %s, want the overdue check and the timeout", line)
	}

	late := state.checks[0].join(time.Hour)
	close(hung.release)
	<-late.done
	if got := late.status(); got != StatusTimeout {
		t.Fatalf("a run that returned after the timeout has the result %q, want %q", got, StatusTimeout)
	}

	// The next run returns in time, passes and says so once.
	wait.Until(t, wait.DefaultTimeout, "a run in time to pass", func() bool {
		return state.Probe(context.Background()).Ready()
	})
	if got := logs.lines(); len(got) != 2 || !strings.Contains(got[1], `"msg":"readiness check passes again"`) {
		t.Fatalf("log = %q, want the timeout and then the recovery", got)
	}
}

func TestPanickingCheckFailsTheProbeNotTheProcess(t *testing.T) {
	t.Parallel()
	var logs logBuffer
	state := patient(logs.logger(),
		Check{Name: "storage", Run: func(context.Context) error { panic("pebble: closed") }},
		passing("raft"))

	report := state.Probe(t.Context())

	want := []Result{{Name: "storage", Status: StatusFailed}, {Name: "raft", Status: StatusOK}}
	if report.Ready() || !slices.Equal(report.Checks, want) {
		t.Fatalf("report = %+v, want %+v", report, want)
	}
	if got := logs.lines(); len(got) != 1 || !strings.Contains(got[0], "readiness check panicked: pebble: closed") {
		t.Fatalf("log = %q, want the panic", got)
	}
	var panicked *PanicError
	if err := runCheck(t.Context(), state.checks[0].check); !errors.As(err, &panicked) || panicked.Value != "pebble: closed" {
		t.Fatalf("runCheck error = %v, want a *PanicError carrying the panic value", err)
	}
}

// A probe repeats every few seconds: the reason is logged when a check stops
// passing and when it passes again, not on every probe.
func TestCheckChangesAreLoggedOnce(t *testing.T) {
	t.Parallel()
	var (
		logs   logBuffer
		broken atomic.Bool
	)
	state := patient(logs.logger(), Check{Name: "storage", Run: func(context.Context) error {
		if broken.Load() {
			return errStorageDown
		}
		return nil
	}})

	state.Probe(t.Context())
	if got := logs.lines(); len(got) != 0 {
		t.Fatalf("a check that passes from the start logged %q", got)
	}

	broken.Store(true)
	state.Probe(t.Context())
	state.Probe(t.Context())
	got := logs.lines()
	if len(got) != 1 || !strings.Contains(got[0], `"msg":"readiness check failed"`) ||
		!strings.Contains(got[0], `"check":"storage"`) || !strings.Contains(got[0], errStorageDown.Error()) {
		t.Fatalf("two failed probes logged %q, want one line with the check and its error", got)
	}

	broken.Store(false)
	state.Probe(t.Context())
	state.Probe(t.Context())
	got = logs.lines()
	if len(got) != 2 || !strings.Contains(got[1], `"msg":"readiness check passes again"`) {
		t.Fatalf("recovery logged %q, want one more line", got)
	}
}

// A caller that disconnects is answered at once, and its impatience is not
// logged as a timeout of the check.
func TestProbeReturnsWhenItsCallerGivesUp(t *testing.T) {
	t.Parallel()
	var logs logBuffer
	hung := newHungCheck()
	state := patient(logs.logger(), hung.check("storage"))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	report := state.Probe(ctx)

	if report.Ready() || report.Checks[0].Status != StatusTimeout {
		t.Fatalf("report = %+v, want the unfinished check reported as timeout", report)
	}
	// Let the run end, so that everything it could log has been logged.
	run := state.checks[0].join(time.Hour)
	close(hung.release)
	<-run.done
	if got := logs.lines(); len(got) != 0 {
		t.Fatalf("a probe whose caller gave up logged %q", got)
	}
}
