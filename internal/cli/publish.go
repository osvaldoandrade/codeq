package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// publication has the flags of codeq topic publish.
type publication struct {
	work
	id string
}

func (a *app) topicPublishCmd() *cobra.Command {
	n := &publication{}
	publish := a.online(func(c *conn, args []string) error {
		messages, err := c.producer()
		if err != nil {
			return err
		}
		m, err := messages.Publish(c.within(answerIn), n.message(args[0]))
		if err != nil {
			c.doubt = "With --message-id " + shellQuote(m.MessageID) + " you can run the command again: it makes no task twice."
			return err
		}
		return c.done("Message published: %s, for %s", m.MessageID, receivers(m.Tasks))
	})
	cmd := &cobra.Command{
		Use:   "publish <topic>",
		Short: "Give a message to the subscriptions of a topic",
		Long: "Gives a message to each subscription of the topic whose filter lets it through, as a task in the queue\n" +
			"<topic>:<subscription>. The task has the ID <message ID>:<subscription>. It is no error when no subscription gets\n" +
			"the message, and the server keeps nothing of it then.\n\n" +
			"When the answer of the server gets lost, or no node leads the cluster, the command sends the message again for up\n" +
			"to 30 seconds. That makes no task twice: without --message-id it gives the message an ID before it sends it.",
		Example: "codeq topic publish orders --message-id order-4711 --payload '{\"total\":12}' --metadata region=eu",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := n.complete(); err != nil {
				return err
			}
			return publish(cmd, args)
		},
	}
	flags := cmd.Flags()
	n.describe(flags, "each task", "the subscription")
	flags.StringVar(&n.id, "message-id", "", "ID of the message. A second message with it is not published")
	flags.StringArrayVar(&n.metadata, flagMetadata, nil, "What the filters of the subscriptions look at, as key=value (repeatable)")
	return prints(cmd, "")
}

// message returns the message for a topic.
func (n *publication) message(topic string) producerclient.PublishRequest {
	t := &n.task
	return producerclient.PublishRequest{
		Topic: topic, MessageID: n.id, Payload: t.Payload, Metadata: t.Metadata, Priority: t.Priority, Webhook: t.Webhook,
		MaxAttempts: t.MaxAttempts, MaxDeferrals: t.MaxDeferrals, RunAt: t.RunAt, DelaySeconds: t.DelaySeconds,
		ConcurrencyKey: t.ConcurrencyKey, ConcurrencyLimit: t.ConcurrencyLimit, TraceParent: t.TraceParent, TraceState: t.TraceState,
	}
}

// receivers says how many subscriptions a message is for.
func receivers(n int) string {
	switch n {
	case 0:
		return "no subscription, so the server keeps nothing of it"
	case 1:
		return "1 subscription"
	default:
		return fmt.Sprintf("%d subscriptions", n)
	}
}
