package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func (a *app) queueCmd() *cobra.Command {
	return group(
		&cobra.Command{Use: nameQueue, Short: "See what waits in the queues, and pause or empty one"},
		a.queueListCmd(), a.queueStatsCmd(), a.queueInspectCmd(), a.queuePauseCmd(), a.queueResumeCmd(), a.queuePurgeCmd(),
	)
}

func (a *app) queueListCmd() *cobra.Command {
	var (
		q adminclient.QueueQuery
		s span
	)
	cmd := &cobra.Command{
		Use:   nameList,
		Short: "List the queues, with how many tasks they have",
		Long: "Lists the queues, with how many of their tasks are ready, delayed, in progress and dead-lettered. A queue is there\n" +
			"while it has a task that has not finished or is dead-lettered, and while it is paused.",
		Example: "codeq queue list",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			columns := []column[*domain.QueueStats]{
				{headQueue, func(q *domain.QueueStats) string { return string(q.Command) }},
				{headReady, func(q *domain.QueueStats) string { return count(q.Ready) }},
				{"DELAYED", func(q *domain.QueueStats) string { return count(q.Delayed) }},
				{"IN PROGRESS", func(q *domain.QueueStats) string { return count(q.InProgress) }},
				{"DLQ", func(q *domain.QueueStats) string { return count(q.DLQ) }},
				{"PAUSED", func(q *domain.QueueStats) string { return moment(q.PausedAt) }},
			}
			if q.AllTenants {
				columns = append([]column[*domain.QueueStats]{{headTenant, func(q *domain.QueueStats) string { return q.TenantID }}}, columns...)
			}
			return printList(c, list[*domain.QueueStats]{
				field: "queues", within: bulkIn, columns: columns,
				page: func(ctx context.Context, limit int, cursor string) ([]*domain.QueueStats, string, error) {
					q.Limit, q.Cursor = limit, cursor
					page, err := c.api.ListQueues(ctx, q)
					if err != nil {
						return nil, "", err
					}
					return page.Queues, page.NextCursor, nil
				},
			}, s)
		}),
	}
	cmd.Flags().BoolVar(&q.AllTenants, "all-tenants", false, "The queues of every tenant. Needs the scope codeq:operator")
	s.flags(cmd, "queues")
	return prints(cmd, formatTable)
}

func count(n int64) string { return strconv.FormatInt(n, 10) }

func (a *app) queueStatsCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "stats <queue>",
		Short:   "Show how many tasks a queue has, and what holds them back",
		Example: "codeq queue stats render_video",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			q, err := c.api.QueueStats(c.within(answerIn), args[0])
			if err != nil {
				return err
			}
			return c.printFields(func() error { return c.priorities(q.ReadyByPriority) }, "readyByPriority")
		}),
	}, formatTable)
}

// priorities prints how many ready tasks have which priority, the highest one first.
func (c *conn) priorities(ready []domain.PriorityCount) error {
	if len(ready) == 0 {
		return nil
	}
	t := newTable(c.stdout, "PRIORITY", headReady)
	for _, of := range ready {
		t.add(strconv.Itoa(of.Priority), count(of.Count))
	}
	return c.below(t)
}

func (a *app) queueInspectCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "inspect <queue>",
		Short:   "Show how many tasks a queue has, on one line",
		Example: "codeq queue inspect render_video",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			q, err := c.api.QueueStats(c.within(answerIn), args[0])
			if err != nil {
				return err
			}
			return c.tell("%s: %d | %s: %d | %s: %d | %s: %d",
				c.ok("READY"), q.Ready, c.warn("DELAYED"), q.Delayed, c.info("IN_PROGRESS"), q.InProgress, c.err("DLQ"), q.DLQ)
		}),
	}, "")
}

func (a *app) queuePauseCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "pause <queue>",
		Short: "Give the tasks of a queue to no worker",
		Long: "Stops the deliveries of a queue until codeq queue resume. Tasks can still be created, and workers finish the ones\n" +
			"that they have. A queue that is paused already keeps its reason.",
		Example: "codeq queue pause render_video --reason 'the GPU nodes are down'",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			pause, err := c.api.PauseQueue(c.within(answerIn), args[0], reason)
			if err != nil {
				return err
			}
			said := fmt.Sprintf("Queue paused: %s, since %s", args[0], moment(pause.PausedAt))
			if pause.PausedBy != "" {
				said += " by " + pause.PausedBy
			}
			if pause.PauseReason != "" {
				said += ", because " + pause.PauseReason
			}
			return c.done("%s", said)
		}),
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Why, for people")
	return prints(cmd, "")
}

func (a *app) queueResumeCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "resume <queue>",
		Short:   "End the pause of a queue",
		Example: "codeq queue resume render_video",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			if _, err := c.api.ResumeQueue(c.within(answerIn), args[0], ""); err != nil {
				return err
			}
			return c.done("Queue resumed: %s", args[0])
		}),
	}, "")
}

func (a *app) queuePurgeCmd() *cobra.Command {
	var state string
	b := bulk{verb: "deleted", more: thereAreMore, sum: func(total int, more bool) any {
		return domain.QueuePurge{Purged: total, Remaining: more}
	}}
	cmd := &cobra.Command{
		Use:   "purge <queue>",
		Short: "Delete the tasks that wait in a queue",
		Long: "Deletes the tasks of a queue that wait in one state, for good, with their results. It also takes the ones that\n" +
			"arrive meanwhile, and workers go on claiming unless the queue is paused. Tasks that a worker holds stay.",
		Example: "codeq queue purge render_video --state dlq",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			queue, from := args[0], domain.QueueState(state)
			if !from.Purgeable() {
				return errors.New("--state is ready, delayed or dlq")
			}
			if err := c.confirm(func() (string, error) { return c.toPurge(queue, from, b.limit) }); err != nil {
				return err
			}
			c.doubt = "codeq queue stats " + shellQuote(queue) + " shows how many tasks are left."
			b.step = func(ctx context.Context, most int) (int, bool, error) {
				done, err := c.api.PurgeQueue(ctx, queue, from, most)
				if err != nil {
					return 0, false, err
				}
				return done.Purged, done.Remaining, nil
			}
			return c.change(b)
		}),
	}
	cmd.Flags().StringVar(&state, flagState, "", "Which tasks: ready, delayed or dlq (required)")
	_ = cmd.MarkFlagRequired(flagState)
	_ = cmd.RegisterFlagCompletionFunc(flagState, cobra.FixedCompletions([]cobra.Completion{
		string(domain.QueueStateReady), string(domain.QueueStateDelayed), string(domain.QueueStateDLQ),
	}, cobra.ShellCompDirectiveNoFileComp))
	b.flags(cmd, "Delete")
	return a.asksFirst(prints(cmd, ""))
}

// toPurge says what a purge deletes.
func (c *conn) toPurge(queue string, state domain.QueueState, limit int) (string, error) {
	q, err := c.api.QueueStats(c.within(answerIn), queue)
	if errors.Is(err, domain.ErrForbidden) { // that is another scope
		return fmt.Sprintf("This deletes the %s tasks of the queue %s, with their results.", state, queue), nil
	}
	if err != nil {
		return "", err
	}
	there := map[domain.QueueState]int64{domain.QueueStateReady: q.Ready, domain.QueueStateDelayed: q.Delayed, domain.QueueStateDLQ: q.DLQ}[state]
	if limit > 0 && int64(limit) < there {
		return fmt.Sprintf("This deletes %d of the %d %s tasks of the queue %s, with their results.", limit, there, state, queue), nil
	}
	return fmt.Sprintf("This deletes the %s tasks of the queue %s (%d), with their results.", state, queue, there), nil
}
