package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

func (a *app) topicCmd() *cobra.Command {
	return group(
		&cobra.Command{
			Use:   "topic",
			Short: "Rules for the tasks of a queue, and who gets the messages of a topic",
			Long: "A topic has the rules for the queue of the same name: how often a task is delivered, for example, and how many\n" +
				"run at once. A queue works without one, by the settings of the server. A topic can also have subscriptions: each\n" +
				"gets every message that is published to the topic, in a queue of its own.",
		},
		a.topicListCmd(), a.topicGetCmd(), a.topicApplyCmd(), a.topicDeleteCmd(), a.topicPublishCmd(), a.subscriptionCmd(),
	)
}

func (a *app) topicListCmd() *cobra.Command {
	var s span
	cmd := &cobra.Command{
		Use:     nameList,
		Short:   "List the topics",
		Example: "codeq topic list",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			return printList(c, list[*adminclient.Topic]{
				field: "topics",
				columns: []column[*adminclient.Topic]{
					{"TOPIC", func(t *adminclient.Topic) string { return t.Name }},
					{"VERSION", func(t *adminclient.Topic) string { return count(t.Version) }},
					{headAttempts, func(t *adminclient.Topic) string { return strconv.Itoa(t.Policy.MaxAttempts) }},
					{"PRIORITIES", func(t *adminclient.Topic) string { return numbers(t.Policy.PriorityTiers) }},
					{"UPDATED", func(t *adminclient.Topic) string { return moment(&t.UpdatedAt) }},
				},
				page: func(ctx context.Context, limit int, cursor string) ([]*adminclient.Topic, string, error) {
					page, err := c.api.ListTopics(ctx, adminclient.TopicQuery{Limit: limit, Cursor: cursor})
					if err != nil {
						return nil, "", err
					}
					return page.Topics, page.NextCursor, nil
				},
			}, s)
		}),
	}
	s.flags(cmd, "topics")
	return prints(cmd, formatTable)
}

// numbers returns numbers with commas between them.
func numbers(all []int) string {
	texts := make([]string, len(all))
	for i, n := range all {
		texts[i] = strconv.Itoa(n)
	}
	return strings.Join(texts, ",")
}

func (a *app) topicGetCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "get <topic>",
		Short:   "Show a topic, with its policy",
		Example: "codeq topic get render_video",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			if _, err := c.api.GetTopic(c.within(answerIn), args[0]); err != nil {
				return err
			}
			return c.printFields(nil)
		}),
	}, formatTable)
}

func (a *app) topicApplyCmd() *cobra.Command {
	return a.appliesOne(&cobra.Command{
		Use:   "apply <topic>",
		Short: "Create a topic, or replace its policy",
		Long: "Creates a topic, or replaces its policy with the one in the file. A setting that the file does not have goes back\n" +
			"to its default. codeq apply does the same for several topics, subscriptions and schedules in one file.",
		Example: "echo '{priorityTiers: [0, 5], maxAttempts: 3}' > policy.yaml\n" +
			"codeq topic apply render_video -f policy.yaml",
		Args: cobra.ExactArgs(1),
	}, kindTopic, func(args []string) (topic, name string) { return "", args[0] })
}

func (a *app) topicDeleteCmd() *cobra.Command {
	return a.asksFirst(&cobra.Command{
		Use:   "delete <topic>",
		Short: "Delete a topic",
		Long: "Deletes a topic with its policy. The tasks stay in the queue, and the settings of the server apply to them. It is\n" +
			"no error when there is no such topic.",
		Example: "codeq topic delete render_video",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			err := c.confirm(func() (string, error) {
				topic, err := c.api.GetTopic(c.within(answerIn), args[0])
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("This deletes the topic %s with its policy, version %d. The tasks stay.", topic.Name, topic.Version), nil
			})
			if err != nil {
				return err
			}
			if err := c.api.DeleteTopic(c.within(answerIn), args[0]); err != nil {
				return err
			}
			return c.say("The topic %s is gone", args[0])
		}),
	})
}
