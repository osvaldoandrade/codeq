package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ciWorkflow is the workflow that runs the full test suite. A test holds it to
// that (workflows_test.go).
const ciWorkflow = "ci.yml"

// The states and the results that GitHub gives a run and its jobs.
const (
	statusCompleted     = "completed"
	conclusionSuccess   = "success"
	conclusionCancelled = "cancelled"
	conclusionSkipped   = "skipped"
	conclusionStale     = "stale"
)

// ciRun is a run of the CI workflow.
type ciRun struct {
	ID         int64  `json:"id"`
	Number     int    `json:"run_number"`
	Event      string `json:"event"`
	Commit     string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Page       string `json:"html_url"`
}

// tested reports whether a run tested, or is testing, exactly this commit. The
// run of a pull request tests a merge of the commit into its base, and one that
// was cancelled says nothing.
func (r *ciRun) tested(commit string) bool {
	if r.Commit != commit || (r.Event != "push" && r.Event != "workflow_dispatch") {
		return false
	}
	switch r.Conclusion {
	case conclusionCancelled, conclusionSkipped, conclusionStale:
		return false
	default:
		return true
	}
}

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

// lastRun returns the last run of CI that tested a commit.
func (g *github) lastRun(ctx context.Context, commit string) (*ciRun, error) {
	var list struct {
		Runs []ciRun `json:"workflow_runs"`
	}
	if err := g.get(ctx, "/actions/workflows/"+ciWorkflow+"/runs?per_page=100&head_sha="+url.QueryEscape(commit), &list); err != nil {
		return nil, err
	}
	var last *ciRun
	for i := range list.Runs {
		run := &list.Runs[i]
		if run.tested(commit) && (last == nil || run.Number > last.Number) {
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
// The run alone is not enough: GitHub calls it a success when a job was
// skipped.
func (w *ciWatch) requireGreen(ctx context.Context, run *ciRun) error {
	var list struct {
		Total int `json:"total_count"`
		Jobs  []struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
		} `json:"jobs"`
	}
	if err := w.github.get(ctx, fmt.Sprintf("/actions/runs/%d/jobs?filter=latest&per_page=100", run.ID), &list); err != nil {
		return err
	}
	if list.Total != len(list.Jobs) || list.Total == 0 {
		return fmt.Errorf("the CI run has %d jobs, and GitHub listed %d of them: %s", list.Total, len(list.Jobs), run.Page)
	}
	names := make([]string, 0, len(list.Jobs))
	var problems []error
	for _, job := range list.Jobs {
		names = append(names, job.Name)
		if job.Conclusion != conclusionSuccess {
			problems = append(problems, fmt.Errorf("the CI job %q ended with %q", job.Name, job.Conclusion))
		}
	}
	if run.Conclusion != conclusionSuccess || len(problems) > 0 {
		problems = append(problems, fmt.Errorf("CI is not green on commit %s, its result is %q: %s", run.Commit, run.Conclusion, run.Page))
		return errors.Join(problems...)
	}
	fmt.Fprintf(w.log, "CI is green on commit %s (%s): %s\n", run.Commit, strings.Join(names, ", "), run.Page)
	return nil
}
