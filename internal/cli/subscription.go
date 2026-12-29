package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// purgeIn is how long a command waits until the server has deleted the tasks of a
// subscription, which it does step by step.
const purgeIn = 10 * time.Minute

func (a *app) subscriptionCmd() *cobra.Command {
	return group(
		&cobra.Command{
			Use:   "subscription",
			Short: "The queues that get the messages of a topic",
			Long: "Each subscription of a topic gets every message that its filter lets through, as a task in a queue of its own. Its\n" +
				"workers claim from the queue <topic>:<subscription>.",
		},
		a.subscriptionListCmd(), a.subscriptionGetCmd(), a.subscriptionApplyCmd(), a.subscriptionDeleteCmd(),
	)
}

func (a *app) subscriptionListCmd() *cobra.Command {
	var s span
	cmd := &cobra.Command{
		Use:     "list <topic>",
		Short:   "List the subscriptions of a topic",
		Example: "codeq topic subscription list orders",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			return printList(c, list[*adminclient.Subscription]{
				field: "subscriptions",
				columns: []column[*adminclient.Subscription]{
					{"SUBSCRIPTION", func(s *adminclient.Subscription) string { return s.Name }},
					{headQueue, func(s *adminclient.Subscription) string { return s.Command }},
					{"VERSION", func(s *adminclient.Subscription) string { return count(s.Version) }},
					{headAttempts, func(s *adminclient.Subscription) string { return strconv.Itoa(s.Policy.MaxAttempts) }},
					{"FILTER", filterOf},
				},
				page: func(ctx context.Context, limit int, cursor string) ([]*adminclient.Subscription, string, error) {
					page, err := c.api.ListSubscriptions(ctx, args[0], adminclient.SubscriptionQuery{Limit: limit, Cursor: cursor})
					if err != nil {
						return nil, "", err
					}
					return page.Subscriptions, page.NextCursor, nil
				},
			}, s)
		}),
	}
	s.flags(cmd, "subscriptions")
	return prints(cmd, formatTable)
}

// filterOf returns the metadata that a message of a subscription has to have.
func filterOf(s *adminclient.Subscription) string {
	if s.Filter == nil {
		return ""
	}
	var texts []string
	for _, key := range slices.Sorted(maps.Keys(s.Filter.Metadata)) {
		texts = append(texts, key+"="+s.Filter.Metadata[key])
	}
	return strings.Join(texts, ", ")
}

func (a *app) subscriptionGetCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "get <topic> <subscription>",
		Short:   "Show a subscription, with its policy and its filter",
		Example: "codeq topic subscription get orders billing",
		Args:    cobra.ExactArgs(2),
		RunE: a.online(func(c *conn, args []string) error {
			if _, err := c.api.GetSubscription(c.within(answerIn), args[0], args[1]); err != nil {
				return err
			}
			return c.printFields(nil)
		}),
	}, formatTable)
}

func (a *app) subscriptionApplyCmd() *cobra.Command {
	return a.appliesOne(&cobra.Command{
		Use:   "apply <topic> <subscription>",
		Short: "Create a subscription, or replace its policy and its filter",
		Long: "Creates a subscription of a topic, or replaces its policy and its filter with what is in the file. The policy has\n" +
			"the settings of a topic, and the filter is the metadata that a message has to have.",
		Example: "echo '{priorityTiers: [0], maxAttempts: 3, filter: {metadata: {region: eu}}}' > billing.yaml\n" +
			"codeq topic subscription apply orders billing -f billing.yaml",
		Args: cobra.ExactArgs(2),
	}, kindSubscription, func(args []string) (topic, name string) { return args[0], args[1] })
}

func (a *app) subscriptionDeleteCmd() *cobra.Command {
	var purge bool
	cmd := &cobra.Command{
		Use:   "delete <topic> <subscription>",
		Short: "Delete a subscription",
		Long: "Deletes a subscription. While tasks wait in its queue the server refuses that, unless --purge deletes them as\n" +
			"well. The tasks that workers hold stay, and can be finished. It is no error when there is no such subscription.",
		Example: "codeq topic subscription delete orders billing",
		Args:    cobra.ExactArgs(2),
		RunE: a.online(func(c *conn, args []string) error {
			topic, name := args[0], args[1]
			if err := c.confirm(func() (string, error) { return c.toUnsubscribe(topic, name, purge) }); err != nil {
				return err
			}
			var err error
			if purge {
				err = c.api.PurgeSubscription(c.within(purgeIn), topic, name)
			} else {
				err = c.api.DeleteSubscription(c.within(answerIn), topic, name)
			}
			switch {
			case !purge && domain.CodeOf(err) == "subscription_in_use":
				return c.about(nil, err, "codeq queue stats "+shellQuote(topic+":"+name)+" counts them, and --purge deletes them as well.")
			case err != nil:
				return err
			default:
				return c.say("The subscription %s of the topic %s is gone", name, topic)
			}
		}),
	}
	cmd.Flags().BoolVar(&purge, "purge", false, "Delete the tasks that wait in its queue as well. Needs the scope codeq:queues:manage too")
	return a.asksFirst(cmd)
}

// toUnsubscribe says what is gone with a subscription.
func (c *conn) toUnsubscribe(topic, name string, purge bool) (string, error) {
	s, err := c.api.GetSubscription(c.within(answerIn), topic, name)
	if err != nil {
		return "", err
	}
	what := fmt.Sprintf("This deletes the subscription %s of the topic %s", name, topic)
	if !purge {
		return what + ". No new message gets there.", nil
	}
	q, err := c.api.QueueStats(c.within(answerIn), s.Command)
	switch {
	case errors.Is(err, domain.ErrForbidden): // that is another scope
		return what + ", with every task that waits in its queue.", nil
	case err != nil:
		return "", err
	default:
		return fmt.Sprintf("%s, with the tasks that wait in its queue (%d).", what, q.Ready+q.Delayed+q.DLQ), nil
	}
}
