package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ciWorkflow is the workflow that runs the full test suite. A test holds it to
// that (workflows_test.go).
const ciWorkflow = "ci.yml"

// noCI says that CI has no result for a commit.
type noCI struct{ commit string }

func (e *noCI) Error() string {
	return fmt.Sprintf("CI has not run on commit %s, or its run was cancelled; run %s on it first", e.commit, ciWorkflow)
}

// requireCI waits until CI is green on a commit. The last run on the commit
// decides, so a run that failed is repaired by running it again. When there is
// none, it starts one on the given ref, or gives CI a moment to start by itself.
func requireCI(ctx context.Context, env *environment, opts options) error {
	ctx, cancel := context.WithTimeoutCause(ctx, opts.wait, fmt.Errorf("CI has no result after %s", opts.wait))
	defer cancel()
	watch := ciWatch{environment: env, opts: opts, since: time.Now()}
	for {
		green, err := watch.look(ctx)
		if green || err != nil {
			return errors.Join(err, context.Cause(ctx))
		}
		if sleep(ctx, opts.poll) != nil {
			return context.Cause(ctx)
		}
	}
}

// ciWatch follows CI on one commit.
type ciWatch struct {
	*environment
	opts    options
	started bool      // the run was started here
	since   time.Time // when CI had to start
	state   string    // the last one that was logged
}

// look reports whether CI is green. A result that is not is an error.
func (w *ciWatch) look(ctx context.Context) (bool, error) {
	run, err := w.github.lastRun(ctx, w.opts.commit)
	var none *noCI
	switch {
	case errors.As(err, &none):
		return false, w.expect(ctx, none)
	case err != nil:
		return false, err
	case run.Status == statusCompleted:
		return true, w.requireGreen(ctx, run)
	case run.Status != w.state:
		w.state = run.Status
		fmt.Fprintf(w.log, "CI is %s: %s\n", w.state, run.Page)
	}
	return false, nil
}

// expect starts the run that is missing, once, and lets some time pass until
// GitHub lists it.
func (w *ciWatch) expect(ctx context.Context, none *noCI) error {
	if w.opts.start != "" && !w.started {
		fmt.Fprintf(w.log, "CI has not run on commit %s; starting it on %s\n", w.opts.commit, w.opts.start)
		w.started, w.since = true, time.Now()
		return w.github.startCI(ctx, w.opts.start)
	}
	if time.Since(w.since) > w.opts.grace {
		return none
	}
	return nil
}

// lastRun returns the last run of CI that tested, or is testing, a commit. One
// that was cancelled says nothing.
func (g *github) lastRun(ctx context.Context, commit string) (*workflowRun, error) {
	runs, err := g.runsOn(ctx, ciWorkflow, commit, eventPush, eventByHand)
	if err != nil {
		return nil, err
	}
	var last *workflowRun
	for i := range runs {
		run := &runs[i]
		if !run.saysNothing() && (last == nil || run.Number > last.Number) {
			last = run
		}
	}
	if last == nil {
		return nil, &noCI{commit: commit}
	}
	return last, nil
}

func (g *github) startCI(ctx context.Context, ref string) error {
	return g.change(ctx, http.MethodPost, "/actions/workflows/"+ciWorkflow+"/dispatches", map[string]string{"ref": ref}, nil)
}

// requireGreen fails unless a run and every one of its jobs ended with success.
func (w *ciWatch) requireGreen(ctx context.Context, run *workflowRun) error {
	jobs, problems, err := w.github.jobsOf(ctx, run, "CI")
	if err != nil {
		return err
	}
	if run.Conclusion != conclusionSuccess || len(problems) > 0 {
		problems = append(problems, fmt.Errorf("CI is not green on commit %s, its result is %q: %s", run.Commit, run.Conclusion, run.Page))
		return errors.Join(problems...)
	}
	fmt.Fprintf(w.log, "CI is green on commit %s (%s): %s\n", run.Commit, strings.Join(jobs, ", "), run.Page)
	return nil
}
