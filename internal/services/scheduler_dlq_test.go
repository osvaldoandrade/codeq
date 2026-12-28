package services

import (
	"context"
	"errors"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const dlqServiceTenant = "tenant-a"

func newDLQService(t *testing.T) (context.Context, SchedulerService) {
	t.Helper()
	now := func() time.Time { return time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC) }
	return context.Background(), NewSchedulerService(openPebbleStores(t).tasks, nil, time.UTC, now, 60, 50, 1, "fixed", 1, 900)
}

// deadLetterViaService creates a one-attempt task, claims it and nacks it.
func deadLetterViaService(t *testing.T, ctx context.Context, svc SchedulerService) *domain.Task {
	t.Helper()
	task, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{}`, 5, "", 1, "", "", "", time.Time{}, 0, dlqServiceTenant)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, ok, err := svc.ClaimTask(ctx, "w", []domain.Command{domain.CmdGenerateMaster}, 60, 0, dlqServiceTenant); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if returned, err := svc.NackTask(ctx, task.ID, "w", dlqServiceTenant, coretask.Nack{Reason: "boom"}); err != nil || !returned.DeadLettered {
		t.Fatalf("nack: %v %v", returned.DeadLettered, err)
	}
	return task
}

func TestRequeueDLQTask(t *testing.T) {
	ctx, svc := newDLQService(t)
	task := deadLetterViaService(t, ctx, svc)

	got, err := svc.RequeueDLQTask(ctx, task.ID)
	if err != nil || got.Status != domain.StatusPending {
		t.Fatalf("requeue = %+v, %v", got, err)
	}
	if _, err := svc.RequeueDLQTask(ctx, task.ID); !errors.Is(err, domain.ErrTaskNotInDLQ) {
		t.Fatalf("second requeue err %v", err)
	}
}

func TestRequeueDLQValidatesAndDefaults(t *testing.T) {
	ctx, svc := newDLQService(t)
	for _, limit := range []int{-1, MaxDLQRequeueLimit + 1} {
		if _, err := svc.RequeueDLQ(ctx, domain.CmdGenerateMaster, dlqServiceTenant, limit); !errors.Is(err, domain.ErrInvalidRequeueLimit) {
			t.Fatalf("limit %d: err %v, want ErrInvalidRequeueLimit", limit, err)
		}
	}
	if _, err := svc.RequeueDLQ(ctx, " ", dlqServiceTenant, 10); err == nil {
		t.Fatal("blank command: want an error")
	}
	res, err := svc.RequeueDLQ(ctx, domain.CmdGenerateMaster, dlqServiceTenant, 0)
	if err != nil || res.Requeued != 0 || res.Remaining {
		t.Fatalf("empty queue: %+v, %v", res, err)
	}

	deadLetterViaService(t, ctx, svc)
	res, err = svc.RequeueDLQ(ctx, domain.CmdGenerateMaster, dlqServiceTenant, 0)
	if err != nil || res.Requeued != 1 || res.Remaining {
		t.Fatalf("default limit: %+v, %v", res, err)
	}
}

func TestDeleteTaskPassesThrough(t *testing.T) {
	ctx, svc := newDLQService(t)
	task := deadLetterViaService(t, ctx, svc)
	if err := svc.DeleteTask(ctx, task.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := svc.GetTask(ctx, task.ID); err == nil {
		t.Fatal("task readable after delete")
	}
}
