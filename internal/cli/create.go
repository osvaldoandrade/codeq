package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// work has the flags that describe a task and do not say which queue it goes to. Those of a
// message describe each of its tasks.
type work struct {
	task     producerclient.CreateRequest
	payload  string
	delay    time.Duration
	metadata []string
}

// describe adds the flags. what is the task in the words of the command, and rules is what
// has the policy for it.
func (w *work) describe(flags *pflag.FlagSet, what, rules string) {
	flags.StringVar(&w.payload, "payload", "", "JSON value for the worker (required)")
	flags.IntVar(&w.task.Priority, "priority", 0, "Priority, 0 to 9: the highest one goes first")
	flags.StringVar(&w.task.Webhook, "webhook", "", "URL that gets the result")
	flags.IntVar(&w.task.MaxAttempts, "max-attempts", 0, "How often "+what+" is delivered at most (default what "+rules+" says)")
	flags.IntVar(&w.task.MaxDeferrals, "max-deferrals", 0, "How often it may be given back unused (default what the server says)")
	flags.Var(timeFlag{&w.task.RunAt}, "run-at", "When it can be claimed, as "+aTime+" (default at once)")
	flags.DurationVar(&w.delay, "delay", 0, "How long from now it can be claimed, such as 90s or 1h30m")
	flags.StringVar(&w.task.ConcurrencyKey, "concurrency-key", "", "Key of tasks of which only so many run at once, for example a customer")
	flags.IntVar(&w.task.ConcurrencyLimit, "concurrency-limit", 0, "How many that are, 1 to 10000 (default what "+rules+" says, or 1)")
	flags.StringVar(&w.task.TraceParent, "trace-parent", "", "Trace that "+what+" belongs to, as in the header traceparent")
	flags.StringVar(&w.task.TraceState, "trace-state", "", "The header tracestate of that trace")
}

// complete checks what the flags say, as far as the server cannot.
func (w *work) complete() error {
	if strings.TrimSpace(w.payload) == "" {
		return errors.New("payload is required")
	}
	var payload json.RawMessage // as it was typed, with every digit of its numbers
	if err := json.Unmarshal([]byte(w.payload), &payload); err != nil {
		return fmt.Errorf("invalid payload JSON: %w", err)
	}
	w.task.Payload = payload
	if w.delay != 0 && w.task.DelaySeconds != 0 {
		return errors.New("--delay and --delay-seconds mean the same: use one of them")
	}
	if w.delay > 0 {
		w.task.DelaySeconds = int((w.delay + time.Second - 1) / time.Second) // no sooner than that
	}
	var err error
	w.task.Metadata, err = pairs("--"+flagMetadata, w.metadata)
	return err
}

// creation has the flags of codeq task create.
type creation struct {
	work
	command string
}

func (a *app) taskCreateCmd() *cobra.Command {
	n := &creation{}
	create := a.online(func(c *conn, _ []string) error {
		tasks, err := c.producer()
		if err != nil {
			return err
		}
		id, err := tasks.Produce(c.within(answerIn), n.task)
		if err != nil {
			c.doubt = n.doubt(id)
			return err
		}
		return c.done("Task created: %s", id)
	})
	cmd := &cobra.Command{
		Use:   nameCreate,
		Short: "Create a task",
		Long: "Creates a task, which waits in the queue with the name in --event until a worker claims it.\n\n" +
			"When the answer of the server gets lost, or no node leads the cluster, the command sends the task again for up\n" +
			"to 30 seconds. That makes no second task: without a key of yours it gives the task an ID before it sends it.",
		Example: "codeq task create --event render_video --priority 5 --payload '{\"jobId\":500}'",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := n.complete(); err != nil {
				return err
			}
			return create(cmd, args)
		},
	}
	n.flags(cmd.Flags())
	return prints(cmd, "")
}

func (n *creation) flags(flags *pflag.FlagSet) {
	n.describe(flags, "the task", "the topic")
	flags.StringVar(&n.task.Command, "event", "", "Queue of the task (required)")
	flags.StringVar(&n.command, "command", "", "Another name for --event")
	flags.IntVar(&n.task.DelaySeconds, "delay-seconds", 0, "The same in seconds")
	flags.Var(timeFlag{&n.task.ExpiresAt}, "expires-at", "When it ends unless it is done, for a topic with such deadlines")
	flags.StringVar(&n.task.TaskID, "task-id", "", "ID of the task. A second task with it is not created")
	flags.StringVar(&n.task.IdempotencyKey, "idempotency-key", "", "Key of this create. A second task with it is not created")
	flags.StringVar(&n.task.DeduplicationKey, "dedup-key", "", "Key of what the task does. Another one is not created while one with it waits")
	flags.StringArrayVar(&n.metadata, flagMetadata, nil, "What to keep with the task, as key=value (repeatable)")
}

// complete checks the queue as well.
func (n *creation) complete() error {
	if n.command != "" && n.task.Command != "" {
		return errors.New("--event and --command mean the same: use one of them")
	}
	n.task.Command = firstNonEmpty(n.task.Command, n.command)
	if n.task.Command == "" {
		return errors.New("event is required")
	}
	// Up to v0.8.0 a negative number means the same as none here.
	n.task.DelaySeconds, n.task.MaxAttempts = max(n.task.DelaySeconds, 0), max(n.task.MaxAttempts, 0)
	return n.work.complete()
}

// doubt says how to find out whether the server has the task, whose ID can be known.
func (n *creation) doubt(id string) string {
	switch {
	case id != "":
		return fmt.Sprintf("codeq task get %s shows the task if there is one. With --task-id %s you can run the command again, and make no second one.", id, id)
	case n.task.IdempotencyKey != "":
		return "Run the command again: with the same idempotency key it makes no second task."
	default:
		return "Look for the task before you run the command again: codeq task list shows what waits in a queue."
	}
}
