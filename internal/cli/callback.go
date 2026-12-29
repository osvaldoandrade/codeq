package cli

import (
	"context"
	"strings"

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
			Long: "The server tells the webhook of a task how the task has ended, and tries again while it gets no 2xx. After the last\n" +
				"attempt the callback has failed, and stays until it is redelivered or its task is gone.",
		},
		a.callbackListCmd(), a.callbackRedeliverCmd(),
	)
}

// attemptOf returns the column with an attempt of a callback, and with what became of the
// last one. Next to the ID of a callback a terminal has no room for two columns.
func attemptOf(state string) column[*adminclient.Callback] {
	if state == callbackPending {
		return column[*adminclient.Callback]{"NEXT ATTEMPT", func(b *adminclient.Callback) string {
			if b.LastError == "" {
				return moment(b.NextAttemptAt)
			}
			return moment(b.NextAttemptAt) + " (last: " + b.LastError + ")"
		}}
	}
	return column[*adminclient.Callback]{"LAST ATTEMPT", func(b *adminclient.Callback) string {
		return strings.TrimSpace(moment(b.LastAttemptAt) + " " + b.LastError)
	}}
}

func (a *app) callbackListCmd() *cobra.Command {
	var (
		state string
		s     span
	)
	cmd := &cobra.Command{
		Use:   nameList,
		Short: "List the callbacks that have failed, or the ones that are still tried",
		Long: "Lists the callbacks that have failed, or the ones that are still tried, each with its last error. -o json also has\n" +
			"the webhook, and how often the server has tried.",
		Example: "codeq callback list --state pending",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			return printList(c, list[*adminclient.Callback]{
				field: "callbacks",
				columns: []column[*adminclient.Callback]{
					{"CALLBACK", func(b *adminclient.Callback) string { return b.ID }},
					attemptOf(state),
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
		Use:   "redeliver <callback>",
		Short: "Send a callback that has failed once more",
		Long: "Has the server send a callback that has failed again, as if it were a new one, and does not wait for that. A callback\n" +
			"that has arrived, or whose task is gone, is not found.",
		Example: "codeq callback redeliver evt-9f2c51d07a3be846-" + anID,
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			if err := c.api.RedeliverCallback(c.within(answerIn), args[0]); err != nil {
				return err
			}
			return c.done("The callback is sent again: %s", args[0])
		}),
	}, "")
}
