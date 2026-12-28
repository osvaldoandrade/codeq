package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// clusterCmd shows and changes the members of a Raft cluster (ADR 0023).
func (a *app) clusterCmd() *cobra.Command {
	return group(
		&cobra.Command{
			Use:   "cluster",
			Short: "Members and leadership of a Raft cluster",
			Long: "Shows and changes the members of a Raft cluster while it serves tasks.\n\n" +
				"The token needs the scope codeq:operator, and every member takes the request.\n" +
				"A command that is interrupted can be run again: the cluster goes on from where it is.",
		},
		a.clusterStatusCmd(), a.clusterMembersCmd(), a.clusterAddCmd(), a.clusterRemoveCmd(), a.clusterTransferCmd(),
	)
}

func (a *app) clusterStatusCmd() *cobra.Command {
	return prints(&cobra.Command{
		Use:   "status",
		Short: "Show which node leads each shard",
		Long: "Shows which node leads each shard, as the node knows it that answers, and what that node is in the shard. Any token\n" +
			"may ask. codeq cluster members shows what the leader knows about every member.",
		Example: "codeq cluster status",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			status, err := c.api.RaftStatus(c.within(answerIn))
			if err != nil {
				return err
			}
			return c.print(func() error { return c.leaders(status) })
		}),
	}, formatTable)
}

func (c *conn) leaders(status *adminclient.RaftStatus) error {
	if !status.Enabled {
		_, err := fmt.Fprintln(c.stdout, "The server runs alone, without a cluster.")
		return err
	}
	t := newTable(c.stdout, "SHARD", "LEADER", "LEADER ADDRESS", "THIS NODE", "ROLE")
	for _, s := range status.Shards {
		role := s.Standing
		if s.IsLeader {
			role = "leader"
		}
		t.add(strconv.Itoa(s.Number), s.LeaderID, firstNonEmpty(s.LeaderHTTPAddr, s.LeaderAddr), s.SelfID, role)
	}
	return t.flush()
}

func (a *app) clusterMembersCmd() *cobra.Command {
	var raw bool
	cmd := &cobra.Command{
		Use:     "members",
		Short:   "List the members of every shard group",
		Example: "codeq cluster members",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			if raw {
				c.format = formatJSON
			}
			cluster, err := c.api.GetCluster(c.within(answerIn))
			if err != nil {
				return err
			}
			return c.print(func() error { return printMembers(c.stdout, cluster) })
		}),
	}
	cmd.Flags().BoolVar(&raw, "json", false, "The same as -o json")
	return prints(cmd, formatTable)
}

func (a *app) clusterAddCmd() *cobra.Command {
	var (
		m      adminclient.Member
		within time.Duration
	)
	cmd := &cobra.Command{
		Use:   "add <id>",
		Short: "Make a node a member of every shard group",
		Long: "Makes a node a member of every shard group and waits until it votes.\n\n" +
			"Start the node first, with raft.join and an empty data directory. Its log says what it waits for.",
		Example: "codeq cluster add node-4 --raft-addr node-4:7000 --http-addr http://node-4:8080",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			m.ID = args[0]
			done, err := c.reshape(within, func(ctx context.Context) (*adminclient.MemberChange, error) { return c.api.AddMember(ctx, m) })
			if err != nil {
				return err
			}
			return c.tell("%s is a member of the cluster and votes in %s", done.ID, groups(done.Shards))
		}),
	}
	cmd.Flags().StringVar(&m.RaftAddr, "raft-addr", "", "Address the other nodes reach its Raft listener at, host:port (required)")
	cmd.Flags().StringVar(&m.HTTPAddr, "http-addr", "", "HTTP base URL the other nodes reach it at (required)")
	cmd.Flags().DurationVar(&within, "timeout", 10*time.Minute, "How long to wait for the node to catch up")
	_ = cmd.MarkFlagRequired("raft-addr")
	_ = cmd.MarkFlagRequired("http-addr")
	return prints(cmd, "")
}

func (a *app) clusterRemoveCmd() *cobra.Command {
	var (
		force  bool
		within time.Duration
	)
	cmd := &cobra.Command{
		Use:   "remove <id>",
		Short: "Take a node out of every shard group",
		Long: "Takes a node out of every shard group, whether it runs or not.\n\n" +
			"The server refuses when too few members would be left to confirm a write. With --force it goes as far as\n" +
			"the members that are left can still decide together, without one to spare.\n\n" +
			"When so many members are lost for good that the others have no leader any more, --force tells the node at\n" +
			"--base-url to go on without the lost member when it starts the next time. Ask one that names every node that is\n" +
			"left (codeq cluster members), give up every lost member there, and restart it within the hour. The others that\n" +
			"are left stop as soon as they notice, and go on with it when they start again: each may have writes that the\n" +
			"others lack, so the cluster waits for all of them. A lost node must never start again with the data it had.",
		Example: "codeq cluster remove node-3",
		Args:    cobra.ExactArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			remove := c.api.RemoveMember
			if force {
				remove = c.api.ForceRemoveMember
			}
			done, err := c.reshape(within, func(ctx context.Context) (*adminclient.MemberChange, error) { return remove(ctx, args[0]) })
			if err != nil {
				return err
			}
			return c.tell("%s", removed(done, c.wire.sent))
		}),
	}
	cmd.Flags().BoolVar(&force, "force", false, "Remove it although the cluster tolerates no further failure after it")
	cmd.Flags().DurationVar(&within, "timeout", 2*time.Minute, "How long to try")
	return prints(cmd, "")
}

// removed says what has become of a node that was to be removed with so many requests.
func removed(done *adminclient.MemberChange, requests int) string {
	switch {
	case done.Recovery != nil:
		return fmt.Sprintf("%[1]s is still a member, because the cluster has lost its quorum\n%[3]s\n"+
			"give up every other lost member on %[2]s as well, restart it, and run this command again; the others that are left follow when they start again\n"+
			"do not restart %[2]s if a node is left that is not named here: it has missed that one, which has to go on instead",
			done.ID, done.Recovery.Restart, toCome(done.Recovery))
	case !done.Changed && requests == 1:
		return "nothing to do: the cluster has no member " + done.ID
	default:
		return done.ID + " is no member of the cluster any more"
	}
}

func (a *app) clusterTransferCmd() *cobra.Command {
	var within time.Duration
	cmd := &cobra.Command{
		Use:     "transfer [id]",
		Short:   "Hand the leadership of every shard group to one member",
		Long:    "Hands the leadership of every shard group to one member: the one that is named, or the one that suits best.",
		Example: "codeq cluster transfer node-2",
		Args:    cobra.MaximumNArgs(1),
		RunE: a.online(func(c *conn, args []string) error {
			to := strings.Join(args, "")
			done, err := c.reshape(within, func(ctx context.Context) (*adminclient.MemberChange, error) { return c.api.TransferLeadership(ctx, to) })
			if err != nil {
				return err
			}
			return c.tell("%s leads %s", done.ID, groups(done.Shards))
		}),
	}
	cmd.Flags().DurationVar(&within, "timeout", 2*time.Minute, "How long to try")
	return prints(cmd, "")
}

func groups(n int) string {
	if n == 1 {
		return "the shard group"
	}
	return fmt.Sprintf("all %d shard groups", n)
}

// repeatAfter separates two requests for the same change of the cluster.
const repeatAfter = time.Second

// reshape asks for a change of the cluster until it is made. The cluster can stop in the
// middle of one, when its leader changes for example, and the same request goes on from
// there.
func (c *conn) reshape(within time.Duration, ask func(ctx context.Context) (*adminclient.MemberChange, error)) (*adminclient.MemberChange, error) {
	c.persistent = true
	ctx := c.within(within)
	for {
		done, err := ask(ctx)
		if err == nil || !passes(err) || ctx.Err() != nil {
			return done, err
		}
		if !c.wire.last.refused() { // the next request tells about a refusal
			reason, _ := withoutPackage(err)
			c.waiting(reason)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("adminclient: %w; the last try: %w", context.Cause(ctx), err)
		case <-time.After(c.pause):
		}
	}
}

// passes reports whether the reason why a change of the cluster has stopped goes away by
// itself.
func passes(err error) bool {
	if errors.Is(err, domain.ErrInternal) {
		return false
	}
	return slices.ContainsFunc([]error{
		domain.ErrMemberNotReady, domain.ErrLeaderUnavailable,
		domain.ErrOutcomeUnknown, domain.ErrLeaderForwardTimeout, domain.ErrLeaderForwardInterrupted,
	}, func(reason error) bool { return errors.Is(err, reason) })
}

// printMembers writes one line for each member of each group. What keeps a member
// from answering can be long, so it comes after the columns.
func printMembers(out io.Writer, cluster *adminclient.Cluster) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "GROUP\tMEMBER\tROLE\tRAFT ADDRESS\tHTTP ADDRESS\tAPPLIED\tLAST CONTACT")
	for _, g := range cluster.Shards {
		for _, m := range g.Members {
			_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\t%s\t%s", g.Number, m.ID, role(m), m.RaftAddr, orDash(m.HTTPAddr), applied(m), lastContact(m))
			if m.Problem != "" {
				_, _ = fmt.Fprint(table, "\t"+printable(m.Problem))
			}
			_, _ = fmt.Fprintln(table)
		}
	}
	for _, m := range cluster.Leftover {
		_, _ = fmt.Fprintf(table, "-\t%s\tnot finished\t%s\t%s\t-\t-\n", m.ID, m.RaftAddr, orDash(m.HTTPAddr))
	}
	err := table.Flush()
	switch {
	case err != nil:
	case cluster.Recovery != nil:
		_, err = fmt.Fprintln(out, toCome(cluster.Recovery))
	case len(cluster.Awaited) > 0:
		_, err = fmt.Fprintf(out, "there is no leader until these have gone on without the lost members as well: %s\n"+
			"start each of them again, or give it up too if it does not come back (codeq cluster remove <id> --force)\n", strings.Join(cluster.Awaited, ", "))
	}
	return err
}

// toCome says what a node does when it starts the next time.
func toCome(r *adminclient.Recovery) string {
	with := "alone"
	if others := slices.DeleteFunc(slices.Clone(r.Stay), func(id string) bool { return id == r.Restart }); len(others) > 0 {
		with = "with " + strings.Join(others, ", ")
	}
	return fmt.Sprintf("%s goes on %s when it starts the next time and leaves %s behind, which must never come back with the old data directory",
		r.Restart, with, strings.Join(r.Lost, ", "))
}

func role(m adminclient.ShardMember) string {
	if m.Leader {
		return "leader"
	}
	return m.Suffrage
}

func applied(m adminclient.ShardMember) string {
	if m.AppliedIndex == nil {
		return "-"
	}
	return strconv.FormatUint(*m.AppliedIndex, 10)
}

func lastContact(m adminclient.ShardMember) string {
	if m.LastContactMs == nil {
		return "-"
	}
	return (time.Duration(*m.LastContactMs) * time.Millisecond).String()
}
