// Command producer creates a task and waits for its result.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	client, err := producerclient.New(producerclient.Config{
		HTTPBaseURL: os.Getenv("CODEQ_URL"), // https://codeq.example.com
		Token:       os.Getenv("CODEQ_PRODUCER_TOKEN"),
	})
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	// The deadline is how long the client goes on trying while the server does not
	// answer.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The number of the order is the ID of the task, so a second run of this
	// program does not send the invoice again.
	id, err := client.Produce(ctx, producerclient.CreateRequest{
		Command: "send-invoice",
		Payload: []byte(`{"order":1042,"to":"ada@example.com"}`),
		TaskID:  "invoice-1042",
	})
	if wait, later := domain.RetryAfter(err); later {
		return fmt.Errorf("the server takes no tasks now, try again in %s: %w", wait, err)
	}
	if err != nil {
		return err
	}

	result, err := client.WaitResult(ctx, id)
	if errors.Is(err, producerclient.ErrNotCompleted) {
		return fmt.Errorf("the invoice was not sent: %s: %s", result.Status, result.Error)
	}
	if err != nil {
		return err
	}
	fmt.Println("sent:", result.Result["messageId"])
	return nil
}
