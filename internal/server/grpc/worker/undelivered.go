package worker

import (
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// undelivered gives back the tasks ev assigns, because ev did not reach the
// worker. A claim commits before the assignment is sent, so without this the
// tasks would stay hidden until their leases ran out, and that would count as
// a delivery (ADR 0016). Any other event is lost with the stream.
func (s *streamSession) undelivered(ev *workerv1.ServerEvent) {
	var assigned []*workerv1.Task
	switch e := ev.Event.(type) {
	case *workerv1.ServerEvent_Task:
		assigned = []*workerv1.Task{e.Task.GetTask()}
	case *workerv1.ServerEvent_TaskBatch:
		assigned = e.TaskBatch.GetTasks()
	}
	if len(assigned) == 0 {
		return
	}
	claimed := make([]*domain.Task, len(assigned))
	for i, t := range assigned {
		claimed[i] = claimOf(t)
	}
	s.release(claimed)
}

// claimOf returns what names the claim behind an assignment: the task, its
// worker and the counters and the lease of this delivery.
func claimOf(t *workerv1.Task) *domain.Task {
	return &domain.Task{
		ID:         t.GetId(),
		Command:    domain.Command(t.GetCommand()),
		TenantID:   t.GetTenantId(),
		WorkerID:   t.GetWorkerId(),
		LeaseUntil: coretask.LeaseText(t.GetLeaseUntil().AsTime()),
		Attempts:   int(t.GetAttempts()),
		Deferrals:  int(t.GetDeferrals()),
	}
}
