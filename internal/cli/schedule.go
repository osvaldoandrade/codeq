package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

func (a *app) scheduleCmd() *cobra.Command {
	return group(
		&cobra.Command{Use: "schedule", Short: "Tasks that the server creates by a cron rule"},
		a.scheduleListCmd(), a.scheduleGetCmd(), a.scheduleApplyCmd(), a.scheduleDeleteCmd(),
		a.schedulePauseCmd(), a.scheduleResumeCmd(), a.scheduleRunCmd(),
	)
}

func (a *app) scheduleListCmd() *cobra.Command {
	var s span
	cmd := &cobra.Command{
		Use:     nameList,
		Short:   "List the schedules, with the time of their next task",
		Example: "codeq schedule list",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			return printList(c, list[*adminclient.Schedule]{
				field: "schedules",
				columns: []column[*adminclient.Schedule]{
					{"SCHEDULE", func(s *adminclient.Schedule) string { return s.Name }},
					{headQueue, func(s *adminclient.Schedule) string { return s.Spec.Command }},
					{"NEXT RUN", nextRun},
					{"CRON", func(s *adminclient.Schedule) string { return s.Spec.Cron }},
				},
				page: func(ctx context.Context, limit int, cursor string) ([]*adminclient.Schedule, string, error) {
					page, err := c.api.ListSchedules(ctx, adminclient.ScheduleQuery{Limit: limit, Cursor: cursor})
					if err != nil {
						return nil, "", err
					}
					return page.Schedules, page.NextCursor, nil
				},
			}, s)
		}),
	}
	s.flags(cmd, "schedules")
	return prints(cmd, formatTable)
}

func nextRun(s *adminclient.Schedule) string {
	if s.Spec.Paused {
		return "paused"
	}
	return moment(s.NextRunAt)
}

func (a *app) scheduleGetCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "get <schedule>",
		Short:   "Show a schedule, with its last runs",
		Example: "codeq schedule get nightly",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			schedule, err := c.api.GetSchedule(c.within(answerIn), args[0])
			if err != nil {
				return err
			}
			return c.printFields(func() error { return c.runs(schedule.RecentRuns) }, "recentRuns")
		}),
	}, formatTable)
}

// runs prints the last runs of a schedule, the latest first.
func (c *conn) runs(recent []adminclient.ScheduleRun) error {
	if len(recent) == 0 {
		return nil
	}
	t := newTable(c.stdout, "RUN", "OUTCOME", "TASK", headError)
	for _, run := range recent {
		at := run.Slot
		if at == nil {
			at = run.FiredAt
		}
		t.add(moment(at), run.Outcome, run.TaskID, run.Error)
	}
	return c.below(t)
}

func (a *app) scheduleApplyCmd() *cobra.Command {
	return a.appliesOne(&cobra.Command{
		Use:   "apply <schedule>",
		Short: "Create a schedule, or replace its rule",
		Long: "Creates a schedule, or replaces what it has with what is in the file: the cron rule, and the task that the server\n" +
			"creates each time. codeq apply does the same for several schedules, topics and subscriptions in one file.",
		Example: "echo '{cron: 0 3 * * *, timezone: America/Sao_Paulo, command: SYNC}' > nightly.yaml\n" +
			"codeq schedule apply nightly -f nightly.yaml",
		Args: cobra.ExactArgs(1),
	}, kindSchedule, func(args []string) (topic, name string) { return "", args[0] })
}

func (a *app) scheduleDeleteCmd() *cobra.Command {
	return a.asksFirst(&cobra.Command{
		Use:     "delete <schedule>",
		Short:   "Delete a schedule",
		Long:    "Deletes a schedule. The tasks that it has created stay. It is no error when there is no such schedule.",
		Example: "codeq schedule delete nightly",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			err := c.confirm(func() (string, error) {
				s, err := c.api.GetSchedule(c.within(answerIn), args[0])
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("This deletes the schedule %s, which creates tasks in the queue %s at %q.", s.Name, s.Spec.Command, s.Spec.Cron), nil
			})
			if err != nil {
				return err
			}
			if err := c.api.DeleteSchedule(c.within(answerIn), args[0]); err != nil {
				return err
			}
			return c.say("The schedule %s is gone", args[0])
		}),
	})
}

func (a *app) schedulePauseCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "pause <schedule>",
		Short:   "Stop a schedule, and keep it",
		Example: "codeq schedule pause nightly",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			if err := c.setPaused(args[0], true); err != nil {
				return err
			}
			return c.done("Schedule paused: %s", args[0])
		}),
	}, "")
}

func (a *app) scheduleResumeCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "resume <schedule>",
		Short:   "Let a paused schedule go on, from now",
		Example: "codeq schedule resume nightly",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			if err := c.setPaused(args[0], false); err != nil {
				return err
			}
			return c.done("Schedule resumed: %s", args[0])
		}),
	}, "")
}

// setPaused changes one setting of a schedule. The API has no request for that, so it puts
// the spec back with the change. What it does not know of the spec would be lost.
func (c *conn) setPaused(name string, paused bool) error {
	c.catchUp()
	before, err := c.api.GetSchedule(c.within(answerIn), name)
	if err != nil {
		return err
	}
	c.settled()
	var stored struct {
		Spec json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(c.answer(), &stored); err != nil {
		return err
	}
	var spec adminclient.ScheduleSpec
	if err := strictly(stored.Spec, &spec); err != nil {
		return advise(err, "Use a codeq of the release of the server: this one would remove that setting from the schedule.")
	}
	// Also when the spec has the setting already. That changes nothing, and it is the answer
	// of the leader, which the node that has sent the spec can be behind.
	spec.Paused = paused
	after, err := c.api.PutSchedule(c.within(answerIn), name, spec)
	if err != nil {
		return err
	}
	c.settled()
	if after.Version > before.Version+1 || c.wire.last.status == http.StatusCreated {
		return advise(fmt.Errorf("meanwhile the schedule %s was changed or deleted, and this has undone that", name),
			"codeq schedule get %s shows what it has now. Make the other change again.", shellQuote(name))
	}
	return nil
}

func (a *app) scheduleRunCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:     "run <schedule>",
		Short:   "Create a task of a schedule now",
		Long:    "Creates a task of a schedule now, also while it is paused. The times of the schedule stay as they are.",
		Example: "codeq schedule run nightly",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			c.doubt = "codeq schedule get " + shellQuote(args[0]) + " shows the last runs. Look there before you run it again: each time makes a task."
			task, err := c.api.RunSchedule(c.within(answerIn), args[0])
			if err != nil {
				return err
			}
			return c.done("Task created: %s", task.ID)
		}),
	}, "")
}
