package worker

import (
	"context"
	"errors"
	"fmt"
	"testing"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// claimingBackend is a Scheduler that always has a task and records the claims
// it gets back. onClaim runs once the tasks are claimed, before the claim
// returns.
type claimingBackend struct {
	Scheduler
	onClaim  func()
	claimed  []*domain.Task
	released []*domain.Task
}

func (b *claimingBackend) AwaitTask(_, _ context.Context, workerID string, commands []domain.Command, _ int, tenantID string) (*domain.Task, error) {
	n := len(b.claimed) + 1
	// Every other lease ends within a second, as the one of a task with a deadline.
	leases := []string{"2026-01-01T00:00:%02d.000000001Z", "2026-01-01T00:00:%02dZ"}
	task := &domain.Task{
		ID: fmt.Sprintf("t%d", n), Command: commands[0], TenantID: tenantID, WorkerID: workerID,
		LeaseUntil: fmt.Sprintf(leases[n%2], n), Attempts: n, Deferrals: n + 1,
	}
	b.claimed = append(b.claimed, task)
	b.onClaim()
	return task, nil
}

func (b *claimingBackend) AwaitManyTasks(ctx, wait context.Context, workerID string, commands []domain.Command, _, max int, tenantID string) ([]*domain.Task, error) {
	out := make([]*domain.Task, max)
	for i := range out {
		out[i], _ = b.AwaitTask(ctx, wait, workerID, commands, 0, tenantID)
	}
	return out, nil
}

func (b *claimingBackend) ReleaseClaims(_ context.Context, claimed []*domain.Task) {
	b.released = append(b.released, claimed...)
}

// claimOverStream opens a session that asks once for count tasks, and returns
// when the server is done with it. refuse is the error of every Send that
// carries an assignment.
func claimOverStream(ctx context.Context, t *testing.T, backend *claimingBackend, count int32, refuse error) *scriptedStream {
	t.Helper()
	claims := &auth.Claims{Subject: "w", Scopes: []string{"codeq:claim"}, EventTypes: []string{"*"}, Raw: map[string]any{"tenantId": "local-tenant"}}
	stream := &scriptedStream{ctx: ctx, refuse: refuse, events: []*workerv1.WorkerEvent{
		{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "tok"}}},
		{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{"render"}, Count: count}}},
	}}
	err := New(backend, nil, mapValidator{"tok": claims}, nil, 60).Stream(stream)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("stream: %v", err)
	}
	return stream
}

// TestTasksThatDoNotReachTheWorkerAreGivenBack: whether the stream ends while
// the server claims or refuses the assignment, every task claimed for it goes
// back, named by the delivery that was lost.
func TestTasksThatDoNotReachTheWorkerAreGivenBack(t *testing.T) {
	for _, count := range []int32{1, 4} {
		for name, lose := range map[string]func(context.CancelFunc) (onClaim func(), refuse error){
			"the stream ends during the claim": func(end context.CancelFunc) (func(), error) { return end, nil },
			"the assignment cannot be sent":    func(context.CancelFunc) (func(), error) { return func() {}, errors.New("transport is closing") },
		} {
			t.Run(fmt.Sprintf("%s, count %d", name, count), func(t *testing.T) {
				ctx, end := context.WithCancel(context.Background())
				defer end()
				onClaim, refuse := lose(end)
				backend := &claimingBackend{onClaim: onClaim}
				claimOverStream(ctx, t, backend, count, refuse)

				if len(backend.claimed) != int(count) || len(backend.released) != int(count) {
					t.Fatalf("%d tasks claimed, %d given back; want %d and every one", len(backend.claimed), len(backend.released), count)
				}
				for i, got := range backend.released {
					want := backend.claimed[i]
					if got.ID != want.ID || got.WorkerID != want.WorkerID || got.TenantID != want.TenantID || got.Command != want.Command ||
						got.LeaseUntil != want.LeaseUntil || got.Attempts != want.Attempts || got.Deferrals != want.Deferrals {
						t.Errorf("task %d given back as %+v, claimed as %+v", i, got, want)
					}
				}
			})
		}
	}
}

// TestTasksThatReachTheWorkerStayWithIt: what was delivered is not given back
// when the stream ends.
func TestTasksThatReachTheWorkerStayWithIt(t *testing.T) {
	for _, count := range []int32{1, 3} {
		backend := &claimingBackend{onClaim: func() {}}
		stream := claimOverStream(context.Background(), t, backend, count, nil)
		assigned := 0
		for _, ev := range stream.sent {
			if ev.GetTask() != nil {
				assigned++
			}
			assigned += len(ev.GetTaskBatch().GetTasks())
		}
		if assigned != int(count) || len(backend.released) != 0 {
			t.Errorf("%d tasks sent, %d given back; want %d sent", assigned, len(backend.released), count)
		}
	}
}
