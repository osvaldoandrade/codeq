package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// nightlyWorkflow is the workflow with the tests that take hours. A test holds it
// to that (workflows_test.go).
const nightlyWorkflow = "chaos-nightly.yml"

// wholeRun is the title of a run of the long tests that gave each of them its
// default time. GitHub does not tell what a run was started with, so the workflow
// says it in the title: a run with other times has another one.
const wholeRun = "Long tests"

// refusal is the reason that a release cannot go on, and what to do about it, in
// lines for the one who makes the release.
type refusal []string

func (r refusal) Error() string { return strings.Join(r, "\n") }

// requireLongTests fails unless the long tests have passed on a commit. They take
// hours, so it neither starts them nor waits for them.
//
// Unlike with CI, the last run does not decide alone. Each run has a seed of its
// own, so one that passes does not take back what another one has found. A run that
// failed has to be repeated itself, which keeps its seed.
func requireLongTests(ctx context.Context, env *environment, opts options) error {
	runs, err := env.github.runsOn(ctx, nightlyWorkflow, opts.commit, eventSchedule, eventByHand)
	if err != nil {
		return err
	}
	found := sortLongRuns(runs)
	if len(found.ended) == 0 && len(found.running) == 0 {
		return notRun(opts, found.others)
	}
	var problems []error
	for _, run := range found.ended {
		problems = append(problems, env.requireWholeRun(ctx, &run))
	}
	for _, run := range found.running {
		// One that is repeated had a result, and that stands until it has another.
		if len(found.ended) == 0 || run.Attempt > 1 {
			problems = append(problems, refusal{
				fmt.Sprintf("the long tests are still running on commit %s: %s", run.Commit, run.Page),
				"Repeat this run when they are green.",
			})
		}
	}
	return errors.Join(problems...)
}

// longRuns are the runs of the long tests on a commit.
type longRuns struct {
	ended, running []workflowRun
	others         []workflowRun // had other times, and do not count
}

func sortLongRuns(runs []workflowRun) longRuns {
	var sorted longRuns
	for _, run := range runs {
		switch {
		case run.Title != wholeRun:
			sorted.others = append(sorted.others, run)
		case run.saysNothing() && run.Attempt == 1:
			// Nobody knows what it would have found.
		case run.Status != statusCompleted:
			sorted.running = append(sorted.running, run)
		default:
			sorted.ended = append(sorted.ended, run)
		}
	}
	return sorted
}

// requireWholeRun fails unless a run of the long tests that has ended, and every
// one of its jobs, had success.
func (env *environment) requireWholeRun(ctx context.Context, run *workflowRun) error {
	jobs, problems, err := env.github.jobsOf(ctx, run, "nightly")
	if err != nil {
		return err
	}
	if run.Conclusion == conclusionSuccess && len(problems) == 0 {
		fmt.Fprintf(env.log, "the long tests are green on commit %s (%s): %s\n", run.Commit, strings.Join(jobs, ", "), run.Page)
		return nil
	}
	return errors.Join(append(problems, refusal{
		fmt.Sprintf("the long tests are not green on commit %s, their result is %q: %s", run.Commit, run.Conclusion, run.Page),
		"Each run has a seed of its own, so another one cannot take that back. When codeQ is not the cause, repeat that run, and then this one:",
		fmt.Sprintf("  gh run rerun %d --failed", run.ID),
	})...)
}

// notRun says that the long tests have no result for a commit. The other runs are
// those that had other times.
func notRun(opts options, others []workflowRun) refusal {
	lines := make(refusal, 0, 3+len(others))
	lines = append(lines,
		fmt.Sprintf("the long tests have not run on commit %s, and every release needs them. Start them while %s is on that commit:", opts.commit, opts.ref),
		fmt.Sprintf("  gh workflow run %s --ref %s", nightlyWorkflow, opts.ref),
		"Repeat this run when they are green. It keeps its commit, also after the next push to the branch.",
	)
	for _, run := range others {
		lines = append(lines, "A run with other times than the default ones does not count: "+run.Page)
	}
	return lines
}
