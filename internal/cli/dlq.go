package cli

import (
	"context"
	"errors"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func (a *app) dlqCmd() *cobra.Command {
	return group(
		&cobra.Command{Use: "dlq", Short: "Tasks that have used up their attempts"},
		a.dlqListCmd(), a.dlqRequeueCmd(),
	)
}

func (a *app) dlqListCmd() *cobra.Command {
	var (
		metadata []string
		s        span
	)
	cmd := &cobra.Command{
		Use:     "list <queue>",
		Short:   "List the dead-lettered tasks of a queue, with their errors",
		Example: "codeq dlq list render_video",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			return c.listTasks(args[0], domain.QueueStateDLQ, metadata, s)
		}),
	}
	metadataFilter(cmd, &metadata)
	s.flags(cmd, "tasks")
	return prints(cmd, formatTable)
}

func (a *app) dlqRequeueCmd() *cobra.Command {
	b := bulk{verb: "requeued", more: thereAreMore, sum: func(total int, more bool) any {
		return domain.DLQRequeue{Requeued: total, Remaining: more}
	}}
	cmd := &cobra.Command{
		Use:   "requeue <queue>",
		Short: "Give the dead-lettered tasks of a queue their attempts again",
		Long: "Puts the dead-lettered tasks that are there now back in their queue, each with all of its attempts. codeq task\n" +
			"requeue does that for a single one.",
		Example: "codeq dlq requeue render_video --limit 10",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			if b.limit == 0 {
				// The tasks that fail again meanwhile could keep the command going for ever.
				q, err := c.api.QueueStats(c.within(answerIn), args[0])
				if err != nil && !errors.Is(err, domain.ErrForbidden) { // that is another scope
					return err
				}
				if err == nil {
					b.limit = int(q.DLQ)
				}
			}
			c.doubt = "codeq queue stats " + shellQuote(args[0]) + " shows how many tasks are left."
			b.step = func(ctx context.Context, most int) (int, bool, error) {
				done, err := c.api.RequeueDeadLetters(ctx, args[0], most)
				if err != nil {
					return 0, false, err
				}
				return done.Requeued, done.Remaining, nil
			}
			return c.change(b)
		}),
	}
	b.flags(cmd, "Requeue")
	return prints(cmd, "")
}
