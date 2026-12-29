// Command worker sends the invoices that the producer example asks for.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	client, err := workerclient.New(workerclient.Config{
		HTTPBaseURL: os.Getenv("CODEQ_URL"), // https://codeq.example.com
		Token:       os.Getenv("CODEQ_WORKER_TOKEN"),
		Commands:    []string{"send-invoice"},
		Concurrency: 4,
	})
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	// The first signal stops the worker, and Run returns once the invoices in hand
	// are sent.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return client.Run(ctx, handle)
}

// invoice is the payload of a task.
type invoice struct {
	Order int    `json:"order"`
	To    string `json:"to"`
}

// sent is the result of a task.
type sent struct {
	MessageID string `json:"messageId"`
}

var errNoSuchAddress = errors.New("no such address")

func handle(ctx context.Context, t workerclient.Task) workerclient.Result {
	var in invoice
	if err := json.Unmarshal(t.Payload, &in); err != nil {
		return workerclient.Failed("the payload is no invoice: " + err.Error())
	}
	id, err := send(ctx, in)
	switch {
	case err == nil:
		return workerclient.Completed(sent{MessageID: id})
	case errors.Is(context.Cause(ctx), workerclient.ErrCancelRequested):
		return workerclient.Cancelled()
	case errors.Is(err, errNoSuchAddress):
		return workerclient.Failed(err.Error()) // no retry helps
	default:
		return workerclient.NackWithBackoff(err.Error())
	}
}

// send stands for the call to a mail server.
func send(ctx context.Context, in invoice) (messageID string, err error) {
	if in.To == "" {
		return "", errNoSuchAddress
	}
	select {
	case <-time.After(100 * time.Millisecond):
		return fmt.Sprintf("message-%d", in.Order), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
