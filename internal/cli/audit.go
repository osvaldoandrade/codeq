package cli

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

func (a *app) auditCmd() *cobra.Command {
	return group(
		&cobra.Command{Use: "audit", Short: "What administrators have changed"},
		a.auditListCmd(),
	)
}

func (a *app) auditListCmd() *cobra.Command {
	var (
		q adminclient.AuditQuery
		s span
	)
	cmd := &cobra.Command{
		Use:   nameList,
		Short: "List what administrators have changed, the newest first",
		Long: "Lists the actions of administrators that changed something or were refused, the newest first. docs/audit.md of the\n" +
			"server names the actions.",
		Example: "codeq audit list --action queue.purge --limit 20",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			columns := []column[*adminclient.AuditRecord]{
				{"TIME", func(r *adminclient.AuditRecord) string { return moment(&r.At) }},
				{"ACTION", func(r *adminclient.AuditRecord) string { return r.Action }},
				{"OUTCOME", func(r *adminclient.AuditRecord) string { return r.Outcome }},
				{"ACTOR", func(r *adminclient.AuditRecord) string { return r.Actor }},
				{"TARGET", func(r *adminclient.AuditRecord) string { return r.Target }},
			}
			if q.AllTenants {
				columns = append([]column[*adminclient.AuditRecord]{{headTenant, func(r *adminclient.AuditRecord) string { return r.TenantID }}}, columns...)
			}
			return printList(c, list[*adminclient.AuditRecord]{
				field: "records", columns: columns,
				page: func(ctx context.Context, limit int, cursor string) ([]*adminclient.AuditRecord, string, error) {
					q.Limit, q.Cursor = limit, cursor
					page, err := c.api.ListAudit(ctx, q)
					if err != nil {
						return nil, "", err
					}
					return page.Records, page.NextCursor, nil
				},
			}, s)
		}),
	}
	flags := cmd.Flags()
	flags.Var(timeFlag{&q.Since}, "since", "Only actions at or after this time, as "+aTime)
	flags.Var(timeFlag{&q.Until}, "until", "Only actions before this time")
	flags.StringVar(&q.Action, "action", "", "Only this action, such as topic.upsert")
	flags.StringVar(&q.Actor, "actor", "", "Only the actions of this subject")
	flags.StringVar(&q.Target, "target", "", "Only the actions on this topic, schedule, queue, task or node")
	flags.BoolVar(&q.AllTenants, "all-tenants", false, "The actions in every tenant. Needs the scope codeq:operator")
	s.flags(cmd, "records")
	return prints(cmd, formatTable)
}
