package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func setupSchedulerTest(t *testing.T, opts ...SchedulerOption) (context.Context, SchedulerService) {
	t.Helper()
	repo := openPebbleStores(t).tasks

	// Create a mock subscription repository for the notifier
	mockSubRepo := &mockSubscriptionRepo{}
	notifier := NewNotifierService(mockSubRepo, nil, "test-secret", 5, nil, ratelimit.Bucket{}, nil)

	now := func() time.Time { return time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC) }
	svc := NewSchedulerService(repo, notifier, nil, time.UTC, now, 60, 50, 5, "exp_full_jitter", 5, 900, opts...)

	return context.Background(), svc
}

// Mock subscription repository
type mockSubscriptionRepo struct{}

func (m *mockSubscriptionRepo) Create(ctx context.Context, sub domain.Subscription, ttlSeconds int) (*domain.Subscription, error) {
	return nil, nil
}

func (m *mockSubscriptionRepo) Get(ctx context.Context, id string) (*domain.Subscription, error) {
	return nil, nil
}

func (m *mockSubscriptionRepo) Heartbeat(ctx context.Context, id, tenantID string, ttlSeconds int) (*domain.Subscription, error) {
	return nil, nil
}

func (m *mockSubscriptionRepo) ListActive(ctx context.Context, cmd domain.Command, tenantID string, now time.Time) ([]domain.Subscription, error) {
	return nil, nil
}

func (m *mockSubscriptionRepo) HasActive(ctx context.Context, cmd domain.Command, tenantID string) bool {
	return false
}

func (m *mockSubscriptionRepo) AllowNotify(ctx context.Context, id string, minIntervalSeconds int) (bool, error) {
	return true, nil
}

func (m *mockSubscriptionRepo) AllowNotifyBatch(ctx context.Context, subs []domain.Subscription) (map[string]bool, error) {
	result := make(map[string]bool, len(subs))
	for _, sub := range subs {
		result[sub.ID] = true
	}
	return result, nil
}

func (m *mockSubscriptionRepo) NextGroupIndex(ctx context.Context, cmd domain.Command, tenantID, groupID string, mod int) (int, error) {
	return 0, nil
}

func (m *mockSubscriptionRepo) CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error) {
	return 0, nil
}

func TestCreateTaskSuccess(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	task, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "https://example.com/webhook", 3, "", "", "", time.Time{}, 0, "")
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if task == nil {
		t.Fatal("Expected task to be non-nil")
	}
	if task.Command != domain.CmdGenerateMaster {
		t.Errorf("Expected command %s, got %s", domain.CmdGenerateMaster, task.Command)
	}
	if task.MaxAttempts != 3 {
		t.Errorf("Expected maxAttempts 3, got %d", task.MaxAttempts)
	}
}

func TestCreateTaskEmptyCommand(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	_, err := svc.CreateTask(ctx, "", `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")

	if !errors.Is(err, errCommandRequired) || !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("Expected errCommandRequired, got %v", err)
	}
}

func TestCreateTaskInvalidWebhook(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	tests := []struct {
		name    string
		webhook string
	}{
		{"invalid url", "not-a-url"},
		{"ftp scheme", "ftp://example.com"},
		{"no host", "http://"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, tt.webhook, 3, "", "", "", time.Time{}, 0, "")
			if !errors.Is(err, errInvalidWebhook) || !errors.Is(err, domain.ErrInvalidRequest) {
				t.Errorf("Expected errInvalidWebhook, got %v", err)
			}
		})
	}
}

func TestCreateTaskDefaultMaxAttempts(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	task, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 0, "", "", "", time.Time{}, 0, "")
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if task.MaxAttempts != 5 {
		t.Errorf("Expected default maxAttempts 5, got %d", task.MaxAttempts)
	}
}

func TestCreateTaskWithDelay(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	task, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 60, "")
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if task == nil {
		t.Fatal("Expected task to be non-nil")
	}
	// Task should be created with delayed visibility
}

func TestCreateTaskWithRunAt(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	runAt := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	task, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", runAt, 0, "")
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if task == nil {
		t.Fatal("Expected task to be non-nil")
	}
}

func TestCreateTaskIdempotent(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	idempotencyKey := "test-key-123"

	task1, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, idempotencyKey, "", "", time.Time{}, 0, "")
	if err != nil {
		t.Fatalf("CreateTask 1 failed: %v", err)
	}

	task2, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, idempotencyKey, "", "", time.Time{}, 0, "")
	if err != nil {
		t.Fatalf("CreateTask 2 failed: %v", err)
	}

	if task1.ID != task2.ID {
		t.Errorf("Expected same task ID for idempotency, got %s and %s", task1.ID, task2.ID)
	}
}

func TestClaimTaskSuccess(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create a task first
	_, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	// Claim the task
	task, ok, err := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if err != nil {
		t.Fatalf("ClaimTask failed: %v", err)
	}
	if !ok {
		t.Fatal("Expected claim to succeed")
	}
	if task == nil {
		t.Fatal("Expected task to be non-nil")
	}
	if task.WorkerID != "worker-1" {
		t.Errorf("Expected worker-1, got %s", task.WorkerID)
	}
}

func TestClaimManyTasks(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	for range 3 {
		if _, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"k":"v"}`, 0, "", 3, "", "", "", time.Time{}, 0, ""); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	if _, err := svc.ClaimManyTasks(ctx, "", nil, 60, 1, ""); err == nil {
		t.Fatal("expected error for empty worker id")
	}
	none, err := svc.ClaimManyTasks(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if err != nil || none != nil {
		t.Fatalf("max<=0: tasks=%v err=%v", none, err)
	}
	tasks, err := svc.ClaimManyTasks(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 0, 2, "")
	if err != nil {
		t.Fatalf("claim many: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("claimed %d, want 2", len(tasks))
	}
	for _, task := range tasks {
		if task.WorkerID != "worker-1" {
			t.Fatalf("worker %s", task.WorkerID)
		}
	}
}

func TestClaimTaskEmptyWorkerID(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	_, _, err := svc.ClaimTask(ctx, "", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")

	if !errors.Is(err, errWorkerRequired) || !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("Expected errWorkerRequired, got %v", err)
	}
}

// TestAClaimNamesACommand: no command is built in, so a claim that names none is
// refused, also when a task of one of the first commands of codeQ is ready.
func TestAClaimNamesACommand(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	ready := map[domain.Command]bool{domain.CmdGenerateMaster: true, domain.CmdGenerateCreative: true}
	for cmd := range ready {
		if _, err := svc.CreateTask(ctx, cmd, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, ""); err != nil {
			t.Fatalf("create %s: %v", cmd, err)
		}
	}
	for _, commands := range [][]domain.Command{nil, {}, {""}, {" ", "\t"}} {
		task, ok, err := svc.ClaimTask(ctx, "worker-1", commands, 60, 0, "")
		if !errors.Is(err, errClaimForNothing) || !errors.Is(err, domain.ErrInvalidRequest) || ok || task != nil {
			t.Errorf("a claim for %q: task %v, %v; want %v", commands, task, err, errClaimForNothing)
		}
		tasks, err := svc.ClaimManyTasks(ctx, "worker-1", commands, 60, 2, "")
		if !errors.Is(err, errClaimForNothing) || len(tasks) != 0 {
			t.Errorf("a claim of two tasks for %q: %v, %v; want %v", commands, tasks, err, errClaimForNothing)
		}
	}
	// The refused claims took nothing, and a blank next to a name is no obstacle.
	for cmd := range ready {
		task, ok, err := svc.ClaimTask(ctx, "worker-1", []domain.Command{"", cmd}, 60, 0, "")
		if err != nil || !ok || task.Command != cmd {
			t.Fatalf("a claim for %s: %v, %v, %v", cmd, task, ok, err)
		}
	}
}

func TestClaimTaskWithWait(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Claim with wait but no tasks available - should timeout quickly
	start := time.Now()
	_, ok, err := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 1, "")
	duration := time.Since(start)

	if err != nil {
		t.Fatalf("ClaimTask failed: %v", err)
	}
	if ok {
		t.Fatal("Expected claim to fail (no tasks)")
	}
	if duration < 500*time.Millisecond {
		t.Errorf("Expected to wait at least 500ms, waited %v", duration)
	}
}

func TestHeartbeatSuccess(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create and claim a task
	_, _ = svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")
	task, ok, _ := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if !ok {
		t.Fatal("Failed to claim task")
	}

	// Heartbeat
	_, err := svc.Heartbeat(ctx, task.ID, "worker-1", "", 30)
	if err != nil {
		t.Errorf("Heartbeat failed: %v", err)
	}
}

func TestHeartbeatDefaultExtend(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create and claim a task
	_, _ = svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")
	task, ok, _ := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if !ok {
		t.Fatal("Failed to claim task")
	}

	// Heartbeat with 0 extend (should use default)
	_, err := svc.Heartbeat(ctx, task.ID, "worker-1", "", 0)
	if err != nil {
		t.Errorf("Heartbeat failed: %v", err)
	}
}

func TestAbandonTask(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create and claim a task
	_, _ = svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")
	task, ok, _ := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if !ok {
		t.Fatal("Failed to claim task")
	}

	// Abandon
	returned, err := svc.Abandon(ctx, task.ID, "worker-1", "")
	if err != nil {
		t.Fatalf("Abandon failed: %v", err)
	}
	if !returned.Deferred || returned.DelaySeconds != 0 || returned.Task.Attempts != 0 || returned.Deferrals() != 1 {
		t.Errorf("abandon = %+v, want a deferral without a delay", returned)
	}
}

func TestNackTaskSuccess(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create and claim a task
	_, _ = svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")
	task, ok, _ := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if !ok {
		t.Fatal("Failed to claim task")
	}

	// Nack
	returned, err := svc.NackTask(ctx, task.ID, "worker-1", "", coretask.Nack{Reason: "test error"})
	if err != nil {
		t.Fatalf("NackTask failed: %v", err)
	}
	if returned.DeadLettered {
		t.Error("Expected task not to be in DLQ on first nack")
	}
	if returned.DelaySeconds != 0 {
		t.Errorf("delaySeconds 0 must requeue immediately, got %d", returned.DelaySeconds)
	}
	again, ok, err := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if err != nil || !ok || again.ID != task.ID {
		t.Fatalf("immediate requeue claim: ok=%v id=%v err=%v", ok, again, err)
	}
}

func TestNackTaskEmptyWorkerID(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	_, err := svc.NackTask(ctx, "task-123", "", "", coretask.Nack{Reason: "error"})

	if !errors.Is(err, errWorkerRequired) || !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("Expected errWorkerRequired, got %v", err)
	}
}

func TestNackTaskNotFound(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	_, err := svc.NackTask(ctx, "nonexistent-task", "worker-1", "", coretask.Nack{Reason: "error"})

	if err == nil {
		t.Fatal("Expected error for nonexistent task")
	}
}

func TestNackTaskWithExplicitDelay(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create and claim a task
	_, _ = svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")
	task, ok, _ := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if !ok {
		t.Fatal("Failed to claim task")
	}

	// Nack with explicit delay
	returned, err := svc.NackTask(ctx, task.ID, "worker-1", "", coretask.Nack{DelaySeconds: 30, Reason: "test error"})
	if err != nil {
		t.Fatalf("NackTask failed: %v", err)
	}
	if returned.DelaySeconds != 30 {
		t.Errorf("Expected delay 30, got %d", returned.DelaySeconds)
	}
}

func TestNackTaskDelayExceedsMax(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create and claim a task
	_, _ = svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")
	task, ok, _ := svc.ClaimTask(ctx, "worker-1", []domain.Command{domain.CmdGenerateMaster}, 60, 0, "")
	if !ok {
		t.Fatal("Failed to claim task")
	}

	// Nack with delay exceeding max (900 seconds)
	returned, err := svc.NackTask(ctx, task.ID, "worker-1", "", coretask.Nack{DelaySeconds: 10000, Reason: "test error"})
	if err != nil {
		t.Fatalf("NackTask failed: %v", err)
	}
	if returned.DelaySeconds != 900 {
		t.Errorf("Expected delay capped at 900, got %d", returned.DelaySeconds)
	}
}

func TestGetTask(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create a task
	created, _ := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")

	// Get the task
	task, err := svc.GetTask(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	if task.ID != created.ID {
		t.Errorf("Expected task ID %s, got %s", created.ID, task.ID)
	}
}

func TestAdminQueues(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	queues, err := svc.AdminQueues(ctx, "")
	if err != nil {
		t.Fatalf("AdminQueues failed: %v", err)
	}
	if queues == nil {
		t.Fatal("Expected queues to be non-nil")
	}
}

func TestQueueStats(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create a task
	_, _ = svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")

	// Get stats
	stats, err := svc.QueueStats(ctx, domain.CmdGenerateMaster, "")
	if err != nil {
		t.Fatalf("QueueStats failed: %v", err)
	}
	if stats == nil {
		t.Fatal("Expected stats to be non-nil")
	}
}

func TestCleanupExpired(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Create some tasks
	_, _ = svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"key":"value"}`, 5, "", 3, "", "", "", time.Time{}, 0, "")

	// Cleanup with a cutoff in the past of the service clock (2024-01-01).
	deleted, err := svc.CleanupExpired(ctx, "", 10, time.Date(2023, 12, 31, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("CleanupExpired failed: %v", err)
	}
	if deleted != 0 {
		t.Errorf("a pending task was removed: deleted = %d", deleted)
	}
}

func TestCleanupExpiredDefaultLimit(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Cleanup with zero limit (should use default 1000)
	deleted, err := svc.CleanupExpired(ctx, "", 0, time.Date(2023, 12, 31, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("CleanupExpired failed: %v", err)
	}
	if deleted < 0 {
		t.Errorf("Expected non-negative deleted count, got %d", deleted)
	}
}

func TestCleanupExpiredZeroBefore(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	// Cleanup with zero time (should use current time from now())
	deleted, err := svc.CleanupExpired(ctx, "", 10, time.Time{})
	if err != nil {
		t.Fatalf("CleanupExpired failed: %v", err)
	}
	if deleted < 0 {
		t.Errorf("Expected non-negative deleted count, got %d", deleted)
	}
}

// TestCleanupExpiredRefusesAFutureCutoff holds the rule that retention ends
// by the clock: the service clock is 2024-01-01, and neither the next day
// nor the next second is accepted, while the clock itself is.
func TestCleanupExpiredRefusesAFutureCutoff(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, before := range []time.Time{now.Add(time.Second), now.Add(24 * time.Hour), now.Add(100 * 365 * 24 * time.Hour)} {
		deleted, err := svc.CleanupExpired(ctx, "", 10, before)
		if !errors.Is(err, domain.ErrCleanupBeforeInFuture) || deleted != 0 {
			t.Fatalf("before=%s: deleted %d, err %v; want ErrCleanupBeforeInFuture", before, deleted, err)
		}
	}
	if _, err := svc.CleanupExpired(ctx, "", 10, now); err != nil {
		t.Fatalf("a cutoff equal to now was refused: %v", err)
	}
}

func TestNewSchedulerServiceDefaults(t *testing.T) {
	repo := openPebbleStores(t).tasks
	mockSubRepo := &mockSubscriptionRepo{}
	notifier := NewNotifierService(mockSubRepo, nil, "test-secret", 5, nil, ratelimit.Bucket{}, nil)

	tests := []struct {
		name               string
		maxAttemptsInput   int
		backoffBaseInput   int
		backoffMaxInput    int
		backoffPolicyInput string
	}{
		{"zero maxAttempts", 0, 5, 900, "exp_full_jitter"},
		{"negative maxAttempts", -1, 5, 900, "exp_full_jitter"},
		{"zero backoff base", 5, 0, 900, "exp_full_jitter"},
		{"zero backoff max", 5, 5, 0, "exp_full_jitter"},
		{"empty policy", 5, 5, 900, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now
			svc := NewSchedulerService(repo, notifier, nil, time.UTC, now, 60, 50, tt.maxAttemptsInput, tt.backoffPolicyInput, tt.backoffBaseInput, tt.backoffMaxInput)
			if svc == nil {
				t.Fatal("Expected service to be non-nil")
			}
		})
	}
}

func TestListTasksValidatesAndDefaults(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	for i := range DefaultListLimit + 1 {
		if _, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{}`, 5, "", 3, "", "", "", time.Time{}, 0, "tenant-a"); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}

	page, err := svc.ListTasks(ctx, domain.CmdGenerateMaster, "tenant-a", domain.QueueStateReady, nil, 0, "")
	if err != nil || len(page.Tasks) != DefaultListLimit || page.NextCursor == "" {
		t.Fatalf("default page = %d tasks, cursor %q, err %v; want %d and a cursor", len(page.Tasks), page.NextCursor, err, DefaultListLimit)
	}
	for _, limit := range []int{-1, MaxListLimit + 1} {
		if _, err := svc.ListTasks(ctx, domain.CmdGenerateMaster, "tenant-a", domain.QueueStateReady, nil, limit, ""); !errors.Is(err, domain.ErrInvalidListLimit) {
			t.Fatalf("limit %d: err %v, want ErrInvalidListLimit", limit, err)
		}
	}
	if _, err := svc.ListTasks(ctx, domain.CmdGenerateMaster, "tenant-a", "pending", nil, 10, ""); !errors.Is(err, domain.ErrInvalidQueueState) {
		t.Fatalf("bad state: err %v, want ErrInvalidQueueState", err)
	}
	if _, err := svc.ListTasks(ctx, " ", "tenant-a", domain.QueueStateReady, nil, 10, ""); err == nil {
		t.Fatal("blank command: want an error")
	}
}

func TestListQueuesValidatesAndDefaults(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	for i := range DefaultListLimit + 1 {
		if _, err := svc.CreateTask(ctx, domain.Command(fmt.Sprintf("queue-%d", i)), `{}`, 5, "", 3, "", "", "", time.Time{}, 0, "tenant-a"); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	for limit, want := range map[int]int{0: DefaultListLimit, 7: 7, MaxListLimit: DefaultListLimit + 1} {
		page, err := svc.ListQueues(ctx, domain.QueueQuery{TenantID: "tenant-a", Limit: limit})
		if err != nil || len(page.Queues) != want || (page.NextCursor == "") != (want > DefaultListLimit) {
			t.Fatalf("limit %d: %d queues, cursor %q, err %v; want %d", limit, len(page.Queues), page.NextCursor, err, want)
		}
	}
	for _, limit := range []int{-1, MaxListLimit + 1} {
		if _, err := svc.ListQueues(ctx, domain.QueueQuery{TenantID: "tenant-a", Limit: limit}); !errors.Is(err, domain.ErrInvalidListLimit) {
			t.Fatalf("limit %d: err %v, want ErrInvalidListLimit", limit, err)
		}
	}
}

func TestListTasksRefusesAFilterNothingCanMatch(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	list := func(metadata map[string]string) error {
		_, err := svc.ListTasks(ctx, domain.CmdGenerateMaster, "tenant-a", domain.QueueStateReady, metadata, 10, "")
		return err
	}
	for name, bad := range map[string]map[string]string{
		"empty key":            {"": "x"},
		"character out of set": {"a b": "x"},
		"long value":           {"owner": strings.Repeat("x", 257)},
	} {
		if err := list(bad); !errors.Is(err, domain.ErrInvalidRequest) {
			t.Errorf("%s: %v, want invalid_request", name, err)
		}
	}
	// The server may set reserved keys, so they can be asked for.
	if err := list(map[string]string{"codeq.owner": "x"}); err != nil {
		t.Errorf("reserved key: %v, want it accepted", err)
	}
}

func TestCreateTaskDeduplicationKeyJoinsWaitingTask(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	first, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"n":1}`, 5, "", 3, "", "sync-1", "", time.Time{}, 0, "tenant-a")
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	again, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"n":2}`, 5, "", 3, "", "sync-1", "", time.Time{}, 0, "tenant-a")
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if again.ID != first.ID || again.DeduplicationKey != "sync-1" {
		t.Fatalf("second create returned %s (key %q), want waiting task %s", again.ID, again.DeduplicationKey, first.ID)
	}
}

func TestCreateTaskRejectsIdempotencyWithDeduplication(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	task, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{}`, 5, "", 3, "order-1", "sync-1", "", time.Time{}, 0, "")
	if !errors.Is(err, domain.ErrDeduplicationWithIdempotency) || task != nil {
		t.Fatalf("got %v, %v; want nil, ErrDeduplicationWithIdempotency", task, err)
	}
}

func TestCreateTaskNamedIDReplaysAndRejectsOtherKeys(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)

	first, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"n":1}`, 5, "", 3, "", "", "ws-1.job-7", time.Time{}, 0, "tenant-a")
	if err != nil || first.ID != "ws-1.job-7" {
		t.Fatalf("named create = %+v, %v", first, err)
	}
	again, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{"n":2}`, 5, "", 3, "", "", "ws-1.job-7", time.Time{}, 0, "tenant-a")
	if err != nil || again.ID != first.ID || again.Payload != `{"n":1}` {
		t.Fatalf("replay = %+v, %v; want the original payload", again, err)
	}
	for _, tc := range []struct {
		name   string
		idem   string
		dedupe string
		id     string
		want   error
	}{
		{name: "with idempotency", idem: "order-1", id: "ws-1.job-8", want: domain.ErrTaskIDWithIdempotency},
		{name: "with deduplication", dedupe: "sync-1", id: "ws-1.job-8", want: domain.ErrTaskIDWithDeduplication},
		{name: "invalid", id: "a/b", want: domain.ErrInvalidTaskID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, err := svc.CreateTask(ctx, domain.CmdGenerateMaster, `{}`, 5, "", 3, tc.idem, tc.dedupe, tc.id, time.Time{}, 0, "tenant-a")
			if !errors.Is(err, tc.want) || task != nil {
				t.Fatalf("got %v, %v; want nil, %v", task, err, tc.want)
			}
		})
	}
}
