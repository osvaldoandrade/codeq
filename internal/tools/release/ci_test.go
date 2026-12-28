package main

import (
	"slices"
	"testing"
)

const (
	statusRunning   = "in_progress"
	conclusionError = "failure"
)

// greenRun is a run of CI on the commit of the release that had success.
func greenRun(number int) *fakeRun {
	return &fakeRun{
		workflow: ciWorkflow, number: number, attempt: 1, title: "a change",
		event: eventPush, commit: testCommit, status: statusCompleted, conclusion: conclusionSuccess,
		jobs: []fakeJob{{"build", conclusionSuccess}, {"test", conclusionSuccess}},
	}
}

func (f *fakeGitHub) ci(args ...string) result {
	f.t.Helper()
	return f.call("", append([]string{"ci", "--commit", testCommit, "--poll", "1ms", "--grace", "20ms"}, args...)...)
}

func TestCommitNeedsAGreenRunOfCI(t *testing.T) {
	t.Parallel()
	const page = "https://github.com/osvaldoandrade/codeq/actions/runs/52000000007"
	cases := map[string]struct {
		run    func(run *fakeRun)
		status int
		log    string
	}{
		"green":             {func(*fakeRun) {}, exitOK, "CI is green on commit " + testCommit + " (build, test): " + page},
		"green, by hand":    {func(r *fakeRun) { r.event = eventByHand }, exitOK, "CI is green"},
		"failed":            {func(r *fakeRun) { r.conclusion, r.jobs[1].conclusion = conclusionError, conclusionError }, exitFailed, `the CI job "test" ended with "failure"`},
		"timed out":         {func(r *fakeRun) { r.conclusion = "timed_out" }, exitFailed, `its result is "timed_out": ` + page},
		"a job was skipped": {func(r *fakeRun) { r.jobs[1].conclusion = conclusionSkipped }, exitFailed, `the CI job "test" ended with "skipped"`},
		"no job":            {func(r *fakeRun) { r.jobs = nil }, exitFailed, "the CI run has 0 jobs"},
		"cancelled":         {func(r *fakeRun) { r.conclusion = conclusionCancelled }, exitFailed, "CI has not run on commit " + testCommit},
		"of a pull request": {func(r *fakeRun) { r.event = "pull_request" }, exitFailed, "CI has not run on commit " + testCommit},
		"of another commit": {func(r *fakeRun) { r.commit = oldCommit }, exitFailed, "CI has not run on commit " + testCommit},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			run := greenRun(7)
			c.run(run)
			f.runs = []*fakeRun{run}
			f.ci().require(t, c.status, c.log)
			if len(f.starts) != 0 {
				t.Errorf("CI was started on %q", f.starts)
			}
		})
	}
}

func TestWaitForCIEnds(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	run := greenRun(7)
	run.status, run.conclusion = statusRunning, ""
	f.runs = []*fakeRun{run}
	f.ci("--wait", "50ms").require(t, exitFailed, "release: CI has no result after 50ms")
}

// A run that failed is repaired by running CI again, and one that fails later
// takes the word of the earlier one back.
func TestLastRunOfCIDecides(t *testing.T) {
	t.Parallel()
	failed := greenRun(8)
	failed.conclusion = conclusionError
	cancelled := greenRun(10)
	cancelled.conclusion = conclusionCancelled
	cases := map[string]struct {
		runs   []*fakeRun
		status int
	}{
		"green after a failure":  {[]*fakeRun{greenRun(9), failed, cancelled}, exitOK},
		"a failure after green":  {[]*fakeRun{failed, greenRun(7)}, exitFailed},
		"in whatever order":      {[]*fakeRun{failed, greenRun(9)}, exitOK},
		"cancelled does not say": {[]*fakeRun{cancelled, greenRun(9)}, exitOK},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.runs = c.runs
			f.ci().require(t, c.status)
		})
	}
}

func TestResultOfCIIsWaitedFor(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	run := greenRun(7)
	run.status, run.conclusion = "queued", ""
	f.runs = []*fakeRun{run}
	f.afterRequest = func() {
		switch f.requests {
		case 3:
			run.status = statusRunning
		case 6:
			run.status, run.conclusion = statusCompleted, conclusionSuccess
		}
	}
	f.ci().require(t, exitOK, "CI is queued", "CI is in_progress", "CI is green")
}

// A tag that somebody pushed by hand can be on a commit that CI never saw.
func TestCIIsStartedOnceWhenItDidNotRun(t *testing.T) {
	t.Parallel()
	cancelled := greenRun(6)
	cancelled.conclusion = conclusionCancelled
	for name, before := range map[string][]*fakeRun{"never": nil, "cancelled": {cancelled}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.runs = before
			seen := 0 // requests since CI was started
			f.afterRequest = func() {
				if len(f.starts) == 0 {
					return
				}
				if seen++; seen == 4 {
					run := greenRun(7)
					run.event = eventByHand
					f.runs = append(f.runs, run)
				}
			}
			f.ci("--start", testTag, "--grace", "1m").require(t, exitOK, "starting it on v1.2.3", "CI is green")
			if !slices.Equal(f.starts, []string{"ci.yml on " + testTag}) {
				t.Errorf("CI was started on %q", f.starts)
			}
		})
	}
}

func TestCIThatDoesNotStartIsAnError(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	f.ci("--start", testTag).require(t, exitFailed, "CI has not run on commit "+testCommit)
	if !slices.Equal(f.starts, []string{"ci.yml on " + testTag}) {
		t.Errorf("CI was started on %q", f.starts)
	}
}

// GitHub is out of order for a moment while a release waits for CI.
func TestWaitForCISurvivesABrokenAnswer(t *testing.T) {
	t.Parallel()
	for request := 1; request <= 2; request++ {
		f := newFakeGitHub(t)
		f.breakAt = request
		f.runs = []*fakeRun{greenRun(7)}
		f.ci().require(t, exitOK, "CI is green")
	}
}
