package main

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/examples/internal/devserver"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// TestTheExample runs the program against a server until it gets the signal to stop.
func TestTheExample(t *testing.T) {
	url := devserver.Start(t)
	t.Setenv("CODEQ_URL", url)
	t.Setenv("CODEQ_WORKER_TOKEN", devserver.Token)
	producer, err := producerclient.New(producerclient.Config{HTTPBaseURL: url, Token: devserver.Token, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = producer.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	ended := make(chan error, 1)
	go func() { ended <- run() }()
	for payload, want := range map[string]struct {
		status    domain.TaskStatus
		reason    string
		messageID any
	}{
		`{"order":1042,"to":"ada@example.com"}`: {domain.StatusCompleted, "", "message-1042"},
		`{"order":1043}`:                        {domain.StatusFailed, "no such address", nil},
		`"hello"`:                               {domain.StatusFailed, "the payload is no invoice: json: cannot unmarshal string into Go value of type main.invoice", nil},
	} {
		id, err := producer.Produce(ctx, producerclient.CreateRequest{Command: "send-invoice", Payload: []byte(payload)})
		if err != nil {
			t.Fatal(err)
		}
		result, err := producer.WaitResult(ctx, id)
		if result == nil {
			t.Fatal(err)
		}
		if result.Status != want.status || result.Error != want.reason || result.Result["messageId"] != want.messageID {
			t.Errorf("%s ends with %+v, want %+v", payload, result, want)
		}
	}

	self, err := os.FindProcess(os.Getpid())
	if err == nil {
		err = self.Signal(syscall.SIGTERM)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err != nil {
		t.Errorf("the program ends with %v", err)
	}
}
