package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

const (
	flagState    = "state"
	flagMetadata = "metadata"

	// anID is the task of the examples.
	anID = "4ba7c340-fc2a-4aa5-90f3-f56cd4edac61"
)

func (a *app) taskCmd() *cobra.Command {
	return group(
		&cobra.Command{Use: nameTask, Short: "Create tasks, look at them and end them"},
		a.taskCreateCmd(), a.taskGetCmd(), a.taskResultCmd(), a.taskListCmd(),
		a.taskCancelCmd(), a.taskRequeueCmd(), a.taskDeleteCmd(), a.taskCleanupCmd(),
	)
}

func (a *app) taskGetCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "get <id>",
		Short:   "Show a task, with its last attempts",
		Example: "codeq task get " + anID + " -o table",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			task, err := c.api.GetTask(c.within(answerIn), args[0])
			if err != nil {
				return err
			}
			return c.printFields(func() error { return c.attempts(task.AttemptLog) }, "attemptLog")
		}),
	}, formatJSON)
}

// attempts prints the attempts of a task, the oldest first.
func (c *conn) attempts(log []domain.Attempt) error {
	if len(log) == 0 {
		return nil
	}
	t := newTable(c.stdout, "ATTEMPT", "OUTCOME", "ENDED", "WORKER", headError)
	for _, attempt := range log {
		t.add(strconv.Itoa(attempt.N), string(attempt.Outcome), moment(&attempt.EndedAt), attempt.WorkerID, attempt.Error)
	}
	return c.below(t)
}

func (a *app) taskResultCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "result <id>",
		Short:   "Show the result of a task that has finished",
		Example: "codeq task result " + anID,
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			tasks, err := c.producer()
			if err != nil {
				return err
			}
			// A task that failed has a result as well: what became of it.
			if _, err := tasks.Result(c.within(answerIn), args[0]); err != nil && !errors.Is(err, producerclient.ErrNotCompleted) {
				return err
			}
			return c.printFields(nil)
		}),
	}, formatJSON)
}

func (a *app) taskListCmd() *cobra.Command {
	var (
		state    string
		metadata []string
		s        span
	)
	cmd := &cobra.Command{
		Use:     "list <queue>",
		Short:   "List the tasks of a queue that are in one state",
		Example: "codeq task list render_video --state inProgress",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			return c.listTasks(args[0], domain.QueueState(state), metadata, s)
		}),
	}
	cmd.Flags().StringVar(&state, flagState, "", "ready, delayed, inProgress, dlq, completed, failed or cancelled (required)")
	_ = cmd.MarkFlagRequired(flagState)
	_ = cmd.RegisterFlagCompletionFunc(flagState, cobra.FixedCompletions([]cobra.Completion{
		string(domain.QueueStateReady), string(domain.QueueStateDelayed), string(domain.QueueStateInProgress), string(domain.QueueStateDLQ),
		string(domain.QueueStateCompleted), string(domain.QueueStateFailed), string(domain.QueueStateCancelled),
	}, cobra.ShellCompDirectiveNoFileComp))
	metadataFilter(cmd, &metadata)
	s.flags(cmd, "tasks")
	return prints(cmd, formatTable)
}

func metadataFilter(cmd *cobra.Command, said *[]string) {
	cmd.Flags().StringArrayVar(said, flagMetadata, nil, "Only tasks with this metadata, as key=value (repeatable)")
}

// listTasks prints the tasks of a queue that are in a state.
func (c *conn) listTasks(queue string, state domain.QueueState, metadata []string, s span) error {
	filter, err := pairs("--"+flagMetadata, metadata)
	if err != nil {
		return err
	}
	return printList(c, list[*domain.Task]{
		field: "tasks", columns: taskColumns(state),
		page: func(ctx context.Context, limit int, cursor string) ([]*domain.Task, string, error) {
			page, err := c.api.ListTasks(ctx, queue, adminclient.TaskQuery{State: state, Metadata: filter, Limit: limit, Cursor: cursor})
			if err != nil {
				return nil, "", err
			}
			return page.Tasks, page.NextCursor, nil
		},
	}, s)
}

// taskColumns returns what is worth knowing about a task in a state.
func taskColumns(state domain.QueueState) []column[*domain.Task] {
	columns := []column[*domain.Task]{
		{"ID", func(t *domain.Task) string { return t.ID }},
		{headAttempts, func(t *domain.Task) string { return strconv.Itoa(t.Attempts) }},
	}
	switch state {
	case domain.QueueStateInProgress:
		return append(columns,
			column[*domain.Task]{"LEASE UNTIL", func(t *domain.Task) string { return t.LeaseUntil }},
			column[*domain.Task]{"WORKER", func(t *domain.Task) string { return t.WorkerID }})
	case domain.QueueStateReady, domain.QueueStateDelayed:
		return append(columns,
			column[*domain.Task]{"PRIORITY", func(t *domain.Task) string { return strconv.Itoa(t.Priority) }},
			column[*domain.Task]{"CREATED", func(t *domain.Task) string { return moment(&t.CreatedAt) }})
	default: // it has finished
		return append(columns,
			column[*domain.Task]{"FINISHED", func(t *domain.Task) string { return moment(t.FinishedAt) }},
			column[*domain.Task]{headError, func(t *domain.Task) string { return t.Error }})
	}
}

func (a *app) taskCancelCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "cancel <id>",
		Short: "Withdraw a task that has not finished",
		Long: "Withdraws a task. One that waits ends at once. For one that a worker holds the worker is told, and decides\n" +
			"how the task ends.",
		Example: "codeq task cancel " + anID + " --reason 'the order was withdrawn'",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			task, err := c.api.CancelTask(c.within(answerIn), args[0], reason)
			switch {
			case err != nil:
				return err
			case task.Status == domain.StatusCancelled:
				return c.done("Task cancelled: %s", task.ID)
			default:
				return c.done("The worker of the task is told to stop, and decides how it ends: %s", task.ID)
			}
		}),
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Why, for people")
	return prints(cmd, "")
}

func (a *app) taskRequeueCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "requeue <id>",
		Short:   "Give a dead-lettered task all of its attempts again",
		Example: "codeq task requeue " + anID,
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			c.doubt = fmt.Sprintf("codeq task get %s shows whether the task is PENDING again.", args[0])
			task, err := c.api.RequeueTask(c.within(answerIn), args[0])
			if err != nil {
				return err
			}
			return c.done("Task requeued: %s", task.ID)
		}),
	}, "")
}

func (a *app) taskDeleteCmd() *cobra.Command {
	return a.asksFirst(&cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a task and its result",
		Long: "Deletes a task with its result, for good. A task that a worker holds cannot be deleted: codeq task cancel\n" +
			"withdraws it.",
		Example: "codeq task delete " + anID,
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			id := args[0]
			err := c.confirm(func() (string, error) {
				task, err := c.api.GetTask(c.within(answerIn), id)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("This deletes the task %s of the queue %s, which is %s, with its result.", id, task.Command, task.Status), nil
			})
			if err != nil {
				return err
			}
			c.doubt = fmt.Sprintf("codeq task get %s shows whether the task is still there.", id)
			if err := c.api.DeleteTask(c.within(answerIn), id); err != nil {
				return err
			}
			return c.say("Task deleted: %s", id)
		}),
	})
}

func (a *app) taskCleanupCmd() *cobra.Command {
	var before time.Time
	// The server does not say whether there are more.
	b := bulk{verb: "deleted", more: "there can be more", sum: func(total int, _ bool) any {
		return struct {
			Deleted int `json:"deleted"`
		}{total}
	}}
	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Delete the finished tasks whose retention has ended",
		Long: "Deletes the finished tasks whose retention has ended, with their results. The server does that by itself a little\n" +
			"later, so this is for a disk that is full.",
		Example: "codeq task cleanup --before 2030-01-31T08:00:00Z",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			err := c.confirm(func() (string, error) {
				ended := "has ended"
				if !before.IsZero() {
					ended = "ended before " + moment(&before)
				}
				return fmt.Sprintf("This deletes the finished tasks of all queues whose retention %s, with their results.", ended), nil
			})
			if err != nil {
				return err
			}
			c.doubt = "Run the command again: it deletes what is left."
			b.step = func(ctx context.Context, most int) (int, bool, error) {
				n, err := c.api.CleanupTasks(ctx, before, most)
				return n, n >= most, err
			}
			return c.change(b)
		}),
	}
	cmd.Flags().Var(timeFlag{&before}, "before", "Only those whose retention ended before this time, as "+aTime+" (default now)")
	b.flags(cmd, "Delete")
	return a.asksFirst(prints(cmd, ""))
}
