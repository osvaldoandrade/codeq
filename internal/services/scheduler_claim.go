package services

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// maxClaimWaitSeconds bounds how long one claim request waits for a task.
const maxClaimWaitSeconds = 30

// Outcomes of a claim attempt, the label of codeq_claim_attempts_total.
const (
	claimOutcomeClaimed = "claimed"
	claimOutcomeEmpty   = "empty"
	claimOutcomeError   = "error"
)

// claimRequest is one claim the scheduler accepted, with its defaults applied.
type claimRequest struct {
	workerID     string
	commands     []domain.Command
	leaseSeconds int
	tenantID     string
}

// newClaim refuses a claim for what it asks, before anything looks for a task,
// and fills in what it leaves open.
func (s *schedulerService) newClaim(workerID string, commands []domain.Command, leaseSeconds int, tenantID string) (claimRequest, error) {
	if workerID == "" {
		return claimRequest{}, errWorkerRequired
	}
	if err := s.limits.ClaimLease(leaseSeconds); err != nil {
		return claimRequest{}, err
	}
	if !namesACommand(commands) {
		return claimRequest{}, errClaimForNothing
	}
	if leaseSeconds <= 0 {
		leaseSeconds = s.defaultLease
	}
	return claimRequest{workerID: workerID, commands: commands, leaseSeconds: leaseSeconds, tenantID: tenantID}, nil
}

// namesACommand reports whether a claim says what it is for. The transports put
// the commands that the worker's grant lists where a request names none, and no
// command is built in.
func namesACommand(commands []domain.Command) bool {
	return slices.ContainsFunc(commands, func(cmd domain.Command) bool { return strings.TrimSpace(string(cmd)) != "" })
}

// AwaitTask claims one task under ctx, waiting for it until wait ends.
func (s *schedulerService) AwaitTask(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, tenantID string) (*domain.Task, error) {
	c, err := s.newClaim(workerID, commands, leaseSeconds, tenantID)
	if err != nil {
		return nil, err
	}
	return s.awaitOne(ctx, wait, c)
}

// AwaitManyTasks claims up to max tasks under ctx, waiting for the first
// until wait ends.
func (s *schedulerService) AwaitManyTasks(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, tenantID string) ([]*domain.Task, error) {
	c, err := s.newClaim(workerID, commands, leaseSeconds, tenantID)
	if err != nil || max <= 0 {
		return nil, err
	}
	var tasks []*domain.Task
	err = s.untilClaimed(ctx, wait, c, func() (bool, error) {
		var err error
		tasks, err = s.claimMany(ctx, c, max)
		if len(tasks) > 0 {
			// One shard can fail after another gave tasks. These are leased
			// to the worker already, so it gets them; the next claim meets
			// the failure.
			return true, nil
		}
		return false, err
	})
	return tasks, err
}

// leaderElsewhere ends a claim that can only get a task from another node. It is for
// a claim over HTTP, which that node can take over with the rest of its wait. A Ready
// of a stream stays: the stream is bound to this node, and a worker that is refused
// may not ask again.
func (s *schedulerService) leaderElsewhere() error {
	if store, ok := s.repo.(shardLeaders); ok {
		return store.LeaderElsewhere()
	}
	return nil
}

func (s *schedulerService) awaitOne(ctx, wait context.Context, c claimRequest) (*domain.Task, error) {
	var task *domain.Task
	err := s.untilClaimed(ctx, wait, c, func() (bool, error) {
		var err error
		task, err = s.claimOne(ctx, c)
		return task != nil, err
	})
	return task, err
}

// claimWithin runs claim until it took something or failed, for waitSeconds at most and
// at least once.
func (s *schedulerService) claimWithin(ctx context.Context, waitSeconds int, c claimRequest, claim func() (bool, error)) error {
	if waitSeconds <= 0 {
		_, err := claim()
		return err
	}
	wait, cancel := context.WithTimeout(ctx, time.Duration(min(waitSeconds, maxClaimWaitSeconds))*time.Second)
	defer cancel()
	return s.untilClaimed(ctx, wait, c, claim)
}

// untilClaimed repeats claim until it took something or failed, and waits for
// activity on the queues of c in between. When wait ends first, or the claims of this
// node do, it returns ctx.Err(), which is nil if only the wait is over.
func (s *schedulerService) untilClaimed(ctx, wait context.Context, c claimRequest, claim func() (bool, error)) error {
	// Under a backlog every claim finds a task at once. None of them waits
	// then, and publishers have nobody to look after.
	if claimed, err := claim(); claimed || err != nil {
		return err
	}
	waiter := s.repo.ClaimWaiter(c.commands, c.tenantID)
	defer waiter.Close()
	wait, giveUp := context.WithCancel(wait)
	defer giveUp()
	defer context.AfterFunc(s.claimsEnd, giveUp)()
	for {
		if claimed, err := claim(); claimed || err != nil {
			return err
		}
		if !waiter.Wait(wait) {
			return ctx.Err()
		}
	}
}

// claimsEnded reports that this node hands out no more tasks, because it stops.
func (s *schedulerService) claimsEnded() bool { return s.claimsEnd.Err() != nil }

// claimOne runs one claim for one task. It returns nil when there is none.
func (s *schedulerService) claimOne(ctx context.Context, c claimRequest) (*domain.Task, error) {
	if s.claimsEnded() {
		return nil, nil
	}
	task, ok, err := s.repo.Claim(ctx, c.workerID, c.commands, c.leaseSeconds, s.requeueInspectLimit, s.maxAttemptsDefault, c.tenantID)
	if err != nil || !ok || task == nil {
		countClaim(0, err)
		return nil, err
	}
	countClaim(1, nil)
	metrics.TaskClaimedTotal.WithLabelValues(metrics.Command(task.Command)).Inc()
	return task, nil
}

// claimMany runs one claim for up to max tasks.
func (s *schedulerService) claimMany(ctx context.Context, c claimRequest, max int) ([]*domain.Task, error) {
	if s.claimsEnded() {
		return nil, nil
	}
	if bc, ok := s.repo.(batchClaimer); ok {
		tasks, err := bc.ClaimMany(ctx, c.workerID, c.commands, c.leaseSeconds, max, s.requeueInspectLimit, s.maxAttemptsDefault, c.tenantID)
		countClaim(len(tasks), err)
		for _, t := range tasks {
			metrics.TaskClaimedTotal.WithLabelValues(metrics.Command(t.Command)).Inc()
		}
		return tasks, err
	}
	// Fallback: loop single claims (no batch optimisation on this backend).
	out := make([]*domain.Task, 0, max)
	for range max {
		task, err := s.claimOne(ctx, c)
		if err != nil {
			return out, err
		}
		if task == nil {
			break
		}
		out = append(out, task)
	}
	return out, nil
}

// countClaim counts one claim attempt against the store by its outcome.
func countClaim(tasks int, err error) {
	outcome := claimOutcomeEmpty
	switch {
	case tasks > 0:
		outcome = claimOutcomeClaimed
	case err != nil:
		outcome = claimOutcomeError
	}
	metrics.ClaimAttemptsTotal.WithLabelValues(outcome).Inc()
}
