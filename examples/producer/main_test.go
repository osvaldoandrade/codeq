package main

import (
	"context"
	"testing"

	"github.com/osvaldoandrade/codeq/examples/internal/devserver"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// TestTheExample runs the program against a server, with a worker for the invoice.
func TestTheExample(t *testing.T) {
	for name, tc := range map[string]struct {
		outcome workerclient.Result
		want    string
	}{
		"the invoice is sent":     {workerclient.Completed(map[string]string{"messageId": "message-1042"}), ""},
		"the invoice is not sent": {workerclient.Failed("no such address"), "the invoice was not sent: FAILED: no such address"},
	} {
		t.Run(name, func(t *testing.T) {
			url := devserver.Start(t)
			t.Setenv("CODEQ_URL", url)
			t.Setenv("CODEQ_PRODUCER_TOKEN", devserver.Token)
			worker, err := workerclient.New(workerclient.Config{HTTPBaseURL: url, Token: devserver.Token, Commands: []string{"send-invoice"}, Insecure: true})
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			ended := make(chan error, 1)
			go func() {
				ended <- worker.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result { return tc.outcome })
			}()
			got := ""
			if err := run(); err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Errorf("the program ends with %q, want %q", got, tc.want)
			}
			stop()
			if err := <-ended; err != nil {
				t.Errorf("the worker ends with %v", err)
			}
		})
	}
}
