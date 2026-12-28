package cli

import (
	"context"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

const (
	callbackFailed  = "failed"
	callbackPending = "pending"
)

func (a *app) callbackCmd() *cobra.Command {
	return group(
		&cobra.Command{
			Use:   "callback",
			Short: "Results that have not arrived at their webhook",
			Long: "The server sends the result of a task to its webhook, and tries again when that does not answer. After the last\n" +
				"attempt the callback has failed, and stays until it is redelivered or its task is gone.",
		},
		a.callbackListCmd(), a.callbackRedeliverCmd(),
	)
}

func (a *app) callbackListCmd() *cobra.Command {
	var (
		state string
		s     span
	)
	cmd := &cobra.Command{
		Use:     nameList,
		Short:   "List the callbacks that have failed, or the ones that are still tried",
		Example: "codeq callback list --state pending",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			attempt := column[*adminclient.Callback]{"LAST ATTEMPT", func(b *adminclient.Callback) string { return moment(b.LastAttemptAt) }}
			if state == callbackPending {
				attempt = column[*adminclient.Callback]{"NEXT ATTEMPT", func(b *adminclient.Callback) string { return moment(b.NextAttemptAt) }}
			}
			return printList(c, list[*adminclient.Callback]{
				field: "callbacks",
				columns: []column[*adminclient.Callback]{
					{"CALLBACK", func(b *adminclient.Callback) string { return b.ID }},
					{headAttempts, func(b *adminclient.Callback) string { return strconv.Itoa(b.Attempts) }},
					attempt,
					{headError, func(b *adminclient.Callback) string { return b.LastError }},
				},
				page: func(ctx context.Context, limit int, cursor string) ([]*adminclient.Callback, string, error) {
					page, err := c.api.ListCallbacks(ctx, adminclient.CallbackQuery{State: state, Limit: limit, Cursor: cursor})
					if err != nil {
						return nil, "", err
					}
					return page.Callbacks, page.NextCursor, nil
				},
			}, s)
		}),
	}
	cmd.Flags().StringVar(&state, flagState, callbackFailed, "Which callbacks: failed, or pending for the ones that are still tried")
	_ = cmd.RegisterFlagCompletionFunc(flagState, cobra.FixedCompletions([]cobra.Completion{callbackFailed, callbackPending}, cobra.ShellCompDirectiveNoFileComp))
	s.flags(cmd, "callbacks")
	return prints(cmd, formatTable)
}

func (a *app) callbackRedeliverCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "redeliver <callback>",
		Short:   "Send a callback that has failed once more",
		Long:    "Has the server send a callback that has failed again, as if it were a new one, and does not wait for that.",
		Example: "codeq callback redeliver evt-1-" + anID,
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			if err := c.api.RedeliverCallback(c.within(answerIn), args[0]); err != nil {
				return err
			}
			return c.done("The callback is sent again: %s", args[0])
		}),
	}, "")
}
