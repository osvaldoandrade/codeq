package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/examples/internal/devserver"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// TestTheExample runs the program twice against a server. The first run finds two dead
// letters, and the second one finds everything as it is to be.
func TestTheExample(t *testing.T) {
	url := devserver.Start(t)
	t.Setenv("CODEQ_URL", url)
	t.Setenv("CODEQ_ADMIN_TOKEN", devserver.Token)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	failTasks(ctx, t, url, map[string]string{"network": "mail server: connection refused", "address": "no such address"})

	admin, err := adminclient.New(adminclient.Config{HTTPBaseURL: url, Token: devserver.Token, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	for range 2 {
		if err := run(); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]domain.TaskStatus{"network": domain.StatusPending, "address": domain.StatusFailed} {
			if task, err := admin.GetTask(ctx, id); err != nil || task.Status != want {
				t.Errorf("the task %s is %+v, %v, want the status %s", id, task, err, want)
			}
		}
	}
	if topic, err := admin.GetTopic(ctx, queue); err != nil || topic.Policy.MaxAttempts != 8 || topic.Policy.MaxConsumers != 20 {
		t.Errorf("the topic is %+v, %v", topic, err)
	}
	if schedule, err := admin.GetSchedule(ctx, "invoice-reminder"); err != nil || schedule.Spec.Command != "remind-invoice" {
		t.Errorf("the schedule is %+v, %v", schedule, err)
	}
}

// failTasks creates tasks with these IDs, and a worker fails them for these reasons.
func failTasks(ctx context.Context, t *testing.T, url string, reasons map[string]string) {
	t.Helper()
	producer, err := producerclient.New(producerclient.Config{HTTPBaseURL: url, Token: devserver.Token, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = producer.Close() }()
	worker, err := workerclient.New(workerclient.Config{HTTPBaseURL: url, Token: devserver.Token, Commands: []string{queue}, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, 1)
	go func() {
		ended <- worker.Run(ctx, func(_ context.Context, task workerclient.Task) workerclient.Result {
			return workerclient.Failed(reasons[task.ID])
		})
	}()
	for id := range reasons {
		if _, err := producer.Produce(ctx, producerclient.CreateRequest{Command: queue, TaskID: id}); err != nil {
			t.Fatal(err)
		}
		if _, err := producer.WaitResult(ctx, id); !errors.Is(err, producerclient.ErrNotCompleted) {
			t.Fatalf("the task %s: %v", id, err)
		}
	}
	stop()
	if err := <-ended; err != nil {
		t.Fatalf("the worker ends with %v", err)
	}
}
