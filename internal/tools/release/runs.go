package main

import (
	"context"
	"fmt"
	"net/url"
	"slices"
)

// The events whose runs count for a release. The run of a pull request tests a
// merge of its commit into the base, and not the commit.
const (
	eventPush     = "push"
	eventSchedule = "schedule"
	eventByHand   = "workflow_dispatch"
)

// The states and the results that GitHub gives a run and its jobs.
const (
	statusCompleted     = "completed"
	conclusionSuccess   = "success"
	conclusionCancelled = "cancelled"
	conclusionSkipped   = "skipped"
	conclusionStale     = "stale"
)

// workflowRun is a run of a workflow. One that is repeated keeps its number, and
// what is here is about its last attempt.
type workflowRun struct {
	ID         int64  `json:"id"`
	Number     int    `json:"run_number"`
	Attempt    int    `json:"run_attempt"`
	Title      string `json:"display_title"`
	Event      string `json:"event"`
	Commit     string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Page       string `json:"html_url"`
}

// saysNothing reports whether a run ended without a result.
func (r *workflowRun) saysNothing() bool {
	switch r.Conclusion {
	case conclusionCancelled, conclusionSkipped, conclusionStale:
		return true
	default:
		return false
	}
}

// runsOn returns the runs of a workflow on exactly this commit that one of the
// events has started.
func (g *github) runsOn(ctx context.Context, workflow, commit string, events ...string) ([]workflowRun, error) {
	var list struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	if err := g.get(ctx, "/actions/workflows/"+workflow+"/runs?per_page=100&head_sha="+url.QueryEscape(commit), &list); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Runs, func(r workflowRun) bool {
		return r.Commit != commit || !slices.Contains(events, r.Event)
	}), nil
}

// jobsOf returns the names of the jobs of a run that has ended, and a problem
// for each that had no success: GitHub calls a run a success when a job of it was
// skipped. kind names the run in the messages. The jobs that a repetition did not
// repeat are there with their result from the attempt before.
func (g *github) jobsOf(ctx context.Context, run *workflowRun, kind string) (names []string, problems []error, err error) {
	var list struct {
		Total int `json:"total_count"`
		Jobs  []struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
		} `json:"jobs"`
	}
	if err := g.get(ctx, fmt.Sprintf("/actions/runs/%d/jobs?filter=latest&per_page=100", run.ID), &list); err != nil {
		return nil, nil, err
	}
	if list.Total != len(list.Jobs) || list.Total == 0 {
		return nil, nil, fmt.Errorf("the %s run has %d jobs, and GitHub listed %d of them: %s", kind, list.Total, len(list.Jobs), run.Page)
	}
	for _, job := range list.Jobs {
		names = append(names, job.Name)
		if job.Conclusion != conclusionSuccess {
			problems = append(problems, fmt.Errorf("the %s job %q ended with %q", kind, job.Name, job.Conclusion))
		}
	}
	return names, problems, nil
}
