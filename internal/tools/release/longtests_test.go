package main

import (
	"fmt"
	"strings"
	"testing"
)

// longRun is a run of the long tests on the commit of the release, changed by the
// given functions. Without one it had success.
func longRun(number int, changes ...func(run *fakeRun)) *fakeRun {
	run := &fakeRun{
		workflow: nightlyWorkflow, number: number, attempt: 1, title: wholeRun,
		event: eventSchedule, commit: testCommit, status: statusCompleted, conclusion: conclusionSuccess,
		jobs: []fakeJob{{"chaos (long)", conclusionSuccess}, {"fuzz", conclusionSuccess}},
	}
	for _, change := range changes {
		change(run)
	}
	return run
}

// What can be different about a run.
func isRunning(r *fakeRun)  { r.status, r.conclusion = statusRunning, "" }
func isRepeated(r *fakeRun) { r.attempt = 2 }
func hasFailed(r *fakeRun)  { r.conclusion, r.jobs[1].conclusion = conclusionError, conclusionError }
func isCancelled(r *fakeRun) {
	r.conclusion, r.jobs[1].conclusion = conclusionCancelled, conclusionCancelled
}
func hasOtherTimes(r *fakeRun) { r.title = "Long tests with other times" }

func (f *fakeGitHub) longTests(ref string, more ...string) result {
	f.t.Helper()
	got := f.call("", append([]string{commandLongTests, "--commit", testCommit, "--ref", ref}, more...)...)
	if len(f.starts) != 0 {
		f.t.Errorf("a workflow was started: %q", f.starts)
	}
	return got
}

func TestReleaseNeedsTheLongTests(t *testing.T) {
	t.Parallel()
	const (
		page     = "https://github.com/osvaldoandrade/codeq/actions/runs/52000000003"
		noResult = "release: the long tests have not run on commit " + testCommit
	)
	cases := map[string]struct {
		run    *fakeRun
		status int
		log    string
	}{
		"green, by night":     {longRun(3), exitOK, "the long tests are green on commit " + testCommit + " (chaos (long), fuzz): " + page + "\n"},
		"green, by hand":      {longRun(3, func(r *fakeRun) { r.event = eventByHand }), exitOK, "the long tests are green"},
		"green when repeated": {longRun(3, isRepeated), exitOK, "the long tests are green"},
		"failed":              {longRun(3, hasFailed), exitFailed, "release: the nightly job \"fuzz\" ended with \"failure\"\nrelease: the long tests are not green on commit " + testCommit + ", their result is \"failure\": " + page},
		"timed out":           {longRun(3, func(r *fakeRun) { r.conclusion = "timed_out" }), exitFailed, `their result is "timed_out": ` + page},
		"a job was skipped":   {longRun(3, func(r *fakeRun) { r.jobs[0].conclusion = conclusionSkipped }), exitFailed, `the nightly job "chaos (long)" ended with "skipped"`},
		"no job":              {longRun(3, func(r *fakeRun) { r.jobs = nil }), exitFailed, "the nightly run has 0 jobs"},
		"running":             {longRun(3, isRunning), exitFailed, "release: the long tests are still running on commit " + testCommit + ": " + page + "\nrelease: Repeat this run when they are green.\n"},
		"cancelled":           {longRun(3, isCancelled), exitFailed, noResult},
		"with other times":    {longRun(3, hasOtherTimes), exitFailed, "A run with other times than the default ones does not count: " + page},
		"without a title":     {longRun(3, func(r *fakeRun) { r.title = "Chaos (nightly)" }), exitFailed, noResult},
		"of another commit":   {longRun(3, func(r *fakeRun) { r.commit = oldCommit }), exitFailed, noResult},
		"of a pull request":   {longRun(3, func(r *fakeRun) { r.event = "pull_request" }), exitFailed, noResult},
		"of another workflow": {longRun(3, func(r *fakeRun) { r.workflow = ciWorkflow }), exitFailed, noResult},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.runs = []*fakeRun{c.run}
			f.longTests("main").require(t, c.status, c.log)
		})
	}
}

// Who cuts a release learns what to do from the log of the run, and finds the
// command there.
func TestMissingLongTestsAreExplained(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	got := f.longTests("release/1.2")
	got.require(t, exitFailed)
	if want := "release: the long tests have not run on commit " + testCommit + ", and every release needs them. Start them while release/1.2 is on that commit:\n" +
		"release:   gh workflow run chaos-nightly.yml --ref release/1.2\n" +
		"release: Repeat this run when they are green. It keeps its commit, also after the next push to the branch.\n"; got.log != want {
		t.Errorf("the log is\n%s\nwant\n%s", got.log, want)
	}
	if f.requests != 1 {
		t.Errorf("it looked %d times, and nothing changes while it waits", f.requests)
	}

	f.runs = []*fakeRun{longRun(3, hasFailed)}
	f.longTests("main").require(t, exitFailed, "\nrelease: Find out why. ", "\nrelease:   gh run rerun 52000000003 --failed\n")
}

// Every run has a seed of its own, so each one that has found something counts.
func TestLongTestsThatFailedAreNotForgotten(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		runs   []*fakeRun
		status int
	}{
		"a failure before green":            {[]*fakeRun{longRun(4), longRun(3, hasFailed)}, exitFailed},
		"a failure after green":             {[]*fakeRun{longRun(4, hasFailed), longRun(3)}, exitFailed},
		"a failure that is repeated":        {[]*fakeRun{longRun(4), longRun(3, isRepeated, isRunning)}, exitFailed},
		"a repetition that was cancelled":   {[]*fakeRun{longRun(4), longRun(3, isRepeated, isCancelled)}, exitFailed},
		"a failure whose repetition passed": {[]*fakeRun{longRun(4), longRun(3, isRepeated)}, exitOK},
		"another run is still running":      {[]*fakeRun{longRun(4, isRunning), longRun(3)}, exitOK},
		"another run was cancelled":         {[]*fakeRun{longRun(4, isCancelled), longRun(3)}, exitOK},
		"another run had other times":       {[]*fakeRun{longRun(4, hasOtherTimes, hasFailed), longRun(3)}, exitOK},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.runs = c.runs
			got := f.longTests("main")
			got.require(t, c.status)
			if strings.Contains(got.log, "have not run") {
				t.Errorf("the log speaks of missing tests:\n%s", got.log)
			}
		})
	}
}

// A release that cannot wait says why. Before its tag is there, that is an
// argument; from then on it is in the message of the tag. Everybody who looks at
// the run finds it in the summary.
func TestUrgentReleaseDoesNotWait(t *testing.T) {
	t.Parallel()
	const reason = "it closes a hole that is public now"
	ways := map[string]func(f *fakeGitHub) (ref string, more []string){
		"before the tag": func(*fakeGitHub) (string, []string) { return "main", []string{"--urgent", reason} },
		"with its tag": func(f *fakeGitHub) (string, []string) {
			f.messages[testTag] = testTag + "\n\nUrgent: " + reason + "\n"
			return testTag, []string{"--tag", testTag}
		},
	}
	const notRun, page = "They have not run on commit " + testCommit, "https://github.com/osvaldoandrade/codeq/actions/runs/52000000003"
	cases := map[string]struct {
		runs    []*fakeRun
		status  int
		summary string // what it has besides the reason
		log     string
	}{
		"nothing has run":            {status: exitOK, summary: notRun},
		"the run was cancelled":      {runs: []*fakeRun{longRun(3, isCancelled)}, status: exitOK, summary: notRun},
		"a run with other times":     {runs: []*fakeRun{longRun(3, hasOtherTimes, hasFailed)}, status: exitOK, summary: notRun},
		"they are running":           {runs: []*fakeRun{longRun(3, isRunning)}, status: exitOK, summary: "They are running on commit " + testCommit + ". Look at the result: " + page + "\n"},
		"a failure that is repeated": {runs: []*fakeRun{longRun(3, isRepeated, isRunning), longRun(2)}, status: exitOK, summary: "Look at the result: " + page + "\n"},
		// What is known already counts, and there is nothing to wait for.
		"they are green":                 {runs: []*fakeRun{longRun(3)}, status: exitOK, log: "the long tests are green"},
		"they have failed":               {runs: []*fakeRun{longRun(3, hasFailed)}, status: exitFailed, log: "gh run rerun 52000000003 --failed"},
		"one has failed, one is running": {runs: []*fakeRun{longRun(4, isRunning), longRun(3, hasFailed)}, status: exitFailed, log: "their result is \"failure\": " + page},
		"another failure is repeated":    {runs: []*fakeRun{longRun(4, isRepeated, isRunning), longRun(3, hasFailed)}, status: exitFailed, log: "their result is \"failure\": " + page},
	}
	for name, c := range cases {
		for way, ask := range ways {
			t.Run(name+", "+way, func(t *testing.T) {
				t.Parallel()
				f := newFakeGitHub(t)
				f.runs = c.runs
				ref, more := ask(f)
				got := f.longTests(ref, more...)
				got.require(t, c.status, c.log)
				if c.summary == "" {
					if got.stdout != "" {
						t.Errorf("the summary speaks of an urgent release:\n%s", got.stdout)
					}
					return
				}
				requireContains(t, got.stdout, "**This release does not wait for the long tests.** The reason: "+reason+"\n\n", c.summary)
				start := fmt.Sprintf("\n\n    gh workflow run chaos-nightly.yml --ref %s\n", ref)
				if strings.Contains(got.stdout, start) != (c.summary == notRun) {
					t.Errorf("the command that starts them belongs there only when they do not run:\n%s", got.stdout)
				}
			})
		}
	}
}

// Without a reason the tag of a release waits like any other.
func TestTagHasToSayWhyItIsUrgent(t *testing.T) {
	t.Parallel()
	messages := map[string]string{
		"nothing but the version": testTag + "\n",
		"no reason":               testTag + "\n\nUrgent:\n",
		"a blank reason":          testTag + "\n\nUrgent:  \n",
		"the word in a sentence":  testTag + "\n\nThis one is Urgent: hurry\n",
	}
	for name, message := range messages {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.messages[testTag] = message
			f.longTests(testTag, "--tag", testTag).require(t, exitFailed, "the long tests have not run on commit "+testCommit)
		})
	}
	t.Run("a plain tag", func(t *testing.T) {
		t.Parallel()
		f := newFakeGitHub(t)
		delete(f.messages, testTag)
		f.longTests(testTag, "--tag", testTag).require(t, exitFailed, "the long tests have not run on commit "+testCommit)
	})
}

// The reason is that of the tag of this commit, and of no other.
func TestReasonIsReadFromTheTagOfTheCommit(t *testing.T) {
	t.Parallel()
	const urgent = testTag + "\n\nUrgent: a reason\n"
	f := newFakeGitHub(t)
	f.tags[testTag], f.messages[testTag] = oldCommit, urgent
	f.longTests(testTag, "--tag", testTag).require(t, exitFailed, "release: the tag v1.2.3 names commit "+oldCommit+", and this release was built from "+testCommit)
	delete(f.tags, testTag)
	f.longTests(testTag, "--tag", testTag).require(t, exitFailed, "release: the tag v1.2.3: ")
}

func TestLongTestsSurviveABrokenAnswer(t *testing.T) {
	t.Parallel()
	for request := 1; request <= 4; request++ {
		f := newFakeGitHub(t)
		f.breakAt = request
		f.runs = []*fakeRun{longRun(3)}
		f.longTests(testTag, "--tag", testTag).require(t, exitOK, "the long tests are green")
		if f.requests != 5 {
			t.Errorf("%d requests were sent, want 4 and the one that was repeated", f.requests)
		}
	}
}
