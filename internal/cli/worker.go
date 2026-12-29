package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// What codeq worker start does with a task.
const (
	ackAbandon  = "abandon"
	ackComplete = "complete"
	ackNack     = "nack"
	ackNone     = "none"
)

const (
	// awaySeconds is how long nobody can claim a task that the worker gives back unused.
	// Otherwise it would get the same one again at once, for ever.
	awaySeconds = 5
	// drainIn is how long the worker waits for the last answers when it stops.
	drainIn = 5 * time.Second

	// flagWaitSeconds is a flag of v0.8.0. The client of the worker decides that now.
	flagWaitSeconds = "wait-seconds"
)

func (a *app) workerCmd() *cobra.Command {
	return group(&cobra.Command{Use: nameWorker, Short: "A worker to try things out with"}, a.workerStartCmd())
}

func (a *app) workerStartCmd() *cobra.Command {
	var (
		events             string
		concurrency, lease int
	)
	w := &worker{kept: map[string]bool{}}
	start := a.online(func(c *conn, _ []string) error {
		w.conn = c
		commands := splitEvents(events)
		if len(commands) == 0 {
			return errors.New("events are required")
		}
		if !slices.Contains([]string{ackAbandon, ackComplete, ackNack, ackNone}, w.ack) {
			return errors.New("ack must be one of: complete, abandon, nack, none")
		}
		return w.run(workerclient.Config{
			HTTPBaseURL: c.baseURL, Token: c.token, Commands: commands,
			Concurrency: max(concurrency, 1), LeaseSeconds: cmp.Or(max(lease, 0), 60), DrainTimeout: drainIn,
			OnSettled: w.settled, HTTPTransport: w, Logger: silent(),
		})
	})
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Claim tasks and say which, to try things out",
		Long: "Claims the tasks of the queues in --events, and prints a line for each. It does no work: --ack says what becomes\n" +
			"of them.\n\n" +
			"  abandon   back to the queue for 5 seconds. That does not count as an attempt\n" +
			"  complete  done, with a small result\n" +
			"  nack      back to the queue as failed, for --nack-delay seconds\n" +
			"  none      nothing: they stay claimed until the lease ends\n\n" +
			"The token needs the scope codeq:claim, codeq:nack for abandon and nack, and codeq:result for complete. The command\n" +
			"goes on until it is interrupted, or until the server refuses its token or its events.",
		Example: "codeq worker start --events render_video --ack complete",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed(flagWaitSeconds) {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s --%s is ignored: the worker waits up to 30 seconds for a task\n", a.warn("[WARN]"), flagWaitSeconds)
			}
			a.asWorker = true
			return start(cmd, args)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&events, "events", "", "Queues to claim from, with commas between them (required)")
	flags.IntVar(&concurrency, "concurrency", 1, "How many tasks to claim at the same time")
	flags.IntVar(&lease, "lease-seconds", 60, "How long a task stays claimed when the worker is gone")
	flags.StringVar(&w.ack, "ack", ackAbandon, "What becomes of the tasks: abandon, complete, nack or none")
	flags.IntVar(&w.nackDelay, "nack-delay", 5, "How many seconds a task waits after a nack")
	flags.Int(flagWaitSeconds, 0, "")
	_ = flags.MarkHidden(flagWaitSeconds)
	_ = cmd.RegisterFlagCompletionFunc("ack", cobra.FixedCompletions([]cobra.Completion{ackAbandon, ackComplete, ackNack, ackNone}, cobra.ShellCompDirectiveNoFileComp))
	return cmd
}

func splitEvents(s string) []string { return withoutBlanks(strings.Split(s, ",")) }

// worker is codeq worker start while it runs. It carries its own requests, see RoundTrip.
type worker struct {
	*conn
	ack       string
	nackDelay int

	mu sync.Mutex
	// kept has the tasks that --ack none leaves claimed.
	kept map[string]bool
	// warned is when the worker has last said that it gets no tasks.
	warned time.Time
}

// run claims tasks until somebody interrupts the command, or until the server refuses for
// good what it asks for.
func (w *worker) run(cfg workerclient.Config) error {
	client, err := workerclient.New(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	source := "producer"
	if strings.TrimSpace(w.workerToken) != "" {
		source = nameWorker
	}
	w.line("%s Worker connected. Listening... (token: %s)", w.info("[INFO]"), source)

	ctx, stop := signal.NotifyContext(w.cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		err = client.Run(ctx, w.handle)
	}()
	select {
	case <-ctx.Done():
	case <-ended:
	}
	if ctx.Err() != nil {
		w.line("%s Stopping...", w.warn("[WARN]"))
		stop() // a second signal ends the process
	}
	<-ended
	return err
}

// handle says which task the worker has got, and returns what becomes of it.
func (w *worker) handle(_ context.Context, t workerclient.Task) workerclient.Result {
	claimed := fmt.Sprintf("%s Task claimed: %s (%s)", w.ok("[OK]"), printable(t.ID), printable(t.Command))
	if w.ack == ackAbandon {
		claimed += fmt.Sprintf(", back in the queue in %d s", awaySeconds)
	}
	w.line("%s", claimed)
	switch w.ack {
	case ackComplete:
		return workerclient.Completed(map[string]any{"handledBy": program, "ts": time.Now().UTC().Format(time.RFC3339)})
	case ackNack:
		return workerclient.Nack(w.nackDelay, program)
	case ackNone:
		w.keep(t.ID)
		return workerclient.Defer(0, "")
	default:
		return workerclient.Defer(awaySeconds, program)
	}
}

// settled says when what --ack wants for a task has not been done.
func (w *worker) settled(t workerclient.Task, err error) {
	if err == nil {
		return
	}
	text, _ := withoutPackage(err)
	if errors.Is(err, domain.ErrForbidden) {
		text += ". Another --ack does without that scope"
	}
	w.line("%s Task %s: --ack %s has failed: %s", w.warn("[WARN]"), printable(t.ID), w.ack, printable(text))
}

// line writes a line to the output, as a whole.
func (w *worker) line(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = fmt.Fprintf(w.stdout, format+"\n", args...)
}
