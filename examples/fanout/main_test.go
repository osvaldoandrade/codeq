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
)

// TestTheExample runs the program twice against a server. In the first run each worker does
// the task of its subscription, and the second one finds both of them done.
func TestTheExample(t *testing.T) {
	url := devserver.Start(t)
	t.Setenv("CODEQ_URL", url)
	t.Setenv("CODEQ_ADMIN_TOKEN", devserver.Token)
	t.Setenv("CODEQ_PRODUCER_TOKEN", devserver.Token)
	t.Setenv("CODEQ_WORKER_TOKEN", devserver.Token)
	for range 2 {
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	admin, err := adminclient.New(adminclient.Config{HTTPBaseURL: url, Token: devserver.Token, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	producer, err := producerclient.New(producerclient.Config{HTTPBaseURL: url, Token: devserver.Token, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = producer.Close() }()
	for id, want := range map[string]string{
		"order-1042:billing": "billing has seen order 1042 over 12",
		"order-1042:search":  "search has seen order 1042 over 12",
	} {
		if task, err := admin.GetTask(ctx, id); err != nil || task.Status != domain.StatusCompleted || task.Attempts != 1 {
			t.Errorf("the task %s is %+v, %v, want one that was done at the first attempt", id, task, err)
		}
		if result, err := producer.WaitResult(ctx, id); err != nil || result.Result["done"] != want {
			t.Errorf("the result of %s is %+v, %v, want %q", id, result, err, want)
		}
	}

	// An order that names no region is for search alone.
	elsewhere, err := producer.Publish(ctx, producerclient.PublishRequest{Topic: "orders"})
	if err != nil || elsewhere.Tasks != 1 {
		t.Fatalf("an order without a region gets %+v, %v, want one task", elsewhere, err)
	}
	if task, err := admin.GetTask(ctx, elsewhere.MessageID+":search"); err != nil || task.Status != domain.StatusPending {
		t.Errorf("the task for search is %+v, %v", task, err)
	}
}

// TestAWorkerThatCannotWork ends the program with the reason, and not at its deadline.
func TestAWorkerThatCannotWork(t *testing.T) {
	url := devserver.Start(t)
	t.Setenv("CODEQ_URL", url)
	t.Setenv("CODEQ_ADMIN_TOKEN", devserver.Token)
	t.Setenv("CODEQ_PRODUCER_TOKEN", devserver.Token)
	t.Setenv("CODEQ_WORKER_TOKEN", "of somebody else")
	if err := run(); !errors.Is(err, domain.ErrUnauthorized) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the program ends with %v, want that the token of the worker is refused", err)
	}
}
