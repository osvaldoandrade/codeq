package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	clusterPath = "/v1/codeq/admin/cluster"

	// addStep is how long the server waits for a new member in one request.
	// Between two of them the operator sees how far the member is, and no
	// proxy on the way takes the request for a dead one.
	addStep = 30 * time.Second
	// answerTimeout bounds one request. The server ends a change after half a
	// minute, and a follower may have waited for a leader before.
	answerTimeout = 90 * time.Second
	// repeatAfter separates two requests for the same change.
	repeatAfter = time.Second
)

// clusterCmd shows and changes the members of a Raft cluster (ADR 0023).
func clusterCmd(baseURL, producerToken, workerToken *string, admin *bool, security *tlsSettings) *cobra.Command {
	connect := func(cmd *cobra.Command) (*operator, error) {
		token := producerAuthToken(*producerToken, *workerToken)
		if token == "" {
			return nil, errors.New("token is required (run `codeq auth login` or set token)")
		}
		c, err := newClient(*baseURL, *producerToken, *workerToken, *admin, security)
		if err != nil {
			return nil, err
		}
		c.httpClient.Timeout = answerTimeout
		return &operator{client: c, token: token, out: cmd.OutOrStdout(), progress: cmd.ErrOrStderr(), pause: repeatAfter}, nil
	}
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Members and leadership of a Raft cluster",
		Long: "Shows and changes the members of a Raft cluster while it serves tasks.\n\n" +
			"The token needs the scope codeq:operator, and every member takes the request.\n" +
			"A command that is interrupted can be run again: the cluster goes on from where it is.",
	}
	cmd.AddCommand(clusterMembersCmd(connect), clusterAddCmd(connect), clusterRemoveCmd(connect), clusterTransferCmd(connect))
	return cmd
}

// connector gives a command its connection to the server.
type connector func(cmd *cobra.Command) (*operator, error)

func clusterMembersCmd(connect connector) *cobra.Command {
	var raw bool
	cmd := &cobra.Command{
		Use:     "members",
		Short:   "List the members of every shard group",
		Example: "codeq cluster members",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := connect(cmd)
			if err != nil {
				return err
			}
			answer, _, err := o.ask(http.MethodGet, clusterPath+"/members", nil)
			if err != nil {
				return err
			}
			var overview membership.Overview
			if raw || json.Unmarshal(answer, &overview) != nil {
				_, err = fmt.Fprintln(o.out, string(answer))
				return err
			}
			return printMembers(o.out, overview)
		},
	}
	cmd.Flags().BoolVar(&raw, "json", false, "Print the answer of the server as it is")
	return cmd
}

func clusterAddCmd(connect connector) *cobra.Command {
	var (
		m      membership.Member
		within time.Duration
	)
	cmd := &cobra.Command{
		Use:   "add <id>",
		Short: "Make a node a member of every shard group",
		Long: "Makes a node a member of every shard group and waits until it votes.\n\n" +
			"Start the node first, with raft.join and an empty data directory. Its log says what it waits for.",
		Example: "codeq cluster add node-4 --raft-addr node-4:7000 --http-addr http://node-4:8080",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := connect(cmd)
			if err != nil {
				return err
			}
			m.ID = args[0]
			path := clusterPath + "/members?timeoutSeconds=" + strconv.Itoa(int(addStep/time.Second))
			outcome, _, err := o.change(http.MethodPost, path, m, within)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(o.out, "%s is a member of the cluster and votes in %s\n", outcome.ID, groups(outcome.Groups))
			return err
		},
	}
	cmd.Flags().StringVar(&m.RaftAddr, "raft-addr", "", "Address the other nodes reach its Raft listener at, host:port")
	cmd.Flags().StringVar(&m.HTTPAddr, "http-addr", "", "HTTP base URL the other nodes reach it at")
	cmd.Flags().DurationVar(&within, "timeout", 10*time.Minute, "How long to wait for the node to catch up")
	_ = cmd.MarkFlagRequired("raft-addr")
	_ = cmd.MarkFlagRequired("http-addr")
	return cmd
}

func clusterRemoveCmd(connect connector) *cobra.Command {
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
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := connect(cmd)
			if err != nil {
				return err
			}
			path := clusterPath + "/members/" + url.PathEscape(args[0]) + "?force=" + strconv.FormatBool(force)
			outcome, requests, err := o.change(http.MethodDelete, path, nil, within)
			if err != nil {
				return err
			}
			return printRemoval(o.out, outcome, requests)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Remove it although the cluster tolerates no further failure after it")
	cmd.Flags().DurationVar(&within, "timeout", 2*time.Minute, "How long to try")
	return cmd
}

func printRemoval(out io.Writer, outcome membership.Outcome, requests int) error {
	var err error
	switch {
	case outcome.Recovery != nil:
		_, err = fmt.Fprintf(out, "%[1]s is still a member, because the cluster has lost its quorum\n%[3]s\n"+
			"give up every other lost member on %[2]s as well, restart it, and run this command again; the others that are left follow when they start again\n"+
			"do not restart %[2]s if a node is left that is not named here: it has missed that one, which has to go on instead\n",
			outcome.ID, outcome.Recovery.Restart, toCome(outcome.Recovery))
	case !outcome.Changed && requests == 1:
		_, err = fmt.Fprintf(out, "nothing to do: the cluster has no member %s\n", outcome.ID)
	default:
		_, err = fmt.Fprintf(out, "%s is no member of the cluster any more\n", outcome.ID)
	}
	return err
}

func clusterTransferCmd(connect connector) *cobra.Command {
	var within time.Duration
	cmd := &cobra.Command{
		Use:     "transfer [id]",
		Short:   "Hand the leadership of every shard group to one member",
		Long:    "Hands the leadership of every shard group to one member: the one that is named, or the one that suits best.",
		Example: "codeq cluster transfer node-2",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := connect(cmd)
			if err != nil {
				return err
			}
			body := map[string]string{}
			if len(args) > 0 {
				body["to"] = args[0]
			}
			outcome, _, err := o.change(http.MethodPost, clusterPath+"/transfer", body, within)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(o.out, "%s leads %s\n", outcome.ID, groups(outcome.Groups))
			return err
		},
	}
	cmd.Flags().DurationVar(&within, "timeout", 2*time.Minute, "How long to try")
	return cmd
}

func groups(n int) string {
	if n == 1 {
		return "the shard group"
	}
	return fmt.Sprintf("all %d shard groups", n)
}

// operator sends the requests of the cluster commands.
type operator struct {
	client        *client
	token         string
	out, progress io.Writer
	pause         time.Duration
}

// change asks for a change until it is made, and returns how many requests that
// took. The cluster can stop in the middle of one, when its leader changes for
// example, and the same request goes on from there.
func (o *operator) change(method, path string, body any, within time.Duration) (outcome membership.Outcome, requests int, err error) {
	deadline, said := time.Now().Add(within), ""
	for {
		requests++
		answer, again, err := o.ask(method, path, body)
		if err == nil {
			return outcome, requests, json.Unmarshal(answer, &outcome)
		}
		if !again {
			return outcome, requests, err
		}
		if time.Now().Add(o.pause).After(deadline) {
			return outcome, requests, fmt.Errorf("not finished after %v: %w; run the command again to go on", within, err)
		}
		if said != err.Error() {
			said = err.Error()
			_, _ = fmt.Fprintln(o.progress, "waiting:", said)
		}
		time.Sleep(o.pause)
	}
}

// ask sends one request. again says that the same request can succeed later, and
// that it does no harm to send it twice.
func (o *operator) ask(method, path string, body any) (answer []byte, again bool, err error) {
	status, answer, err := o.client.request(method, path, o.token, body)
	var dial *net.OpError
	switch {
	case err != nil:
		// Nobody has got a request that has no connection. The address is wrong,
		// or the node is down.
		return nil, !errors.As(err, &dial) || dial.Op != "dial", err
	case status < http.StatusMultipleChoices:
		return answer, false, nil
	}
	var refused domain.Error
	if json.Unmarshal(answer, &refused) != nil || refused.Code == "" {
		// A proxy has answered, or something that is not codeQ.
		return nil, status >= http.StatusBadGateway, fmt.Errorf("error (%d): %s", status, answer)
	}
	return nil, passes(refused.Code), &refused
}

// passes reports whether the reason of a refusal goes away by itself.
func passes(code string) bool {
	switch code {
	case domain.ErrLeaderUnavailable.Code, domain.ErrMemberNotReady.Code, domain.ErrOutcomeUnknown.Code,
		domain.ErrLeaderForwardTimeout.Code, domain.ErrLeaderForwardInterrupted.Code:
		return true
	default:
		return false
	}
}

// printMembers writes one line for each member of each group. What keeps a member
// from answering can be long, so it comes after the columns.
func printMembers(out io.Writer, overview membership.Overview) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "GROUP\tMEMBER\tROLE\tRAFT ADDRESS\tHTTP ADDRESS\tAPPLIED\tLAST CONTACT")
	for _, g := range overview.Groups {
		for _, m := range g.Members {
			_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\t%s\t%s", g.Number, m.ID, role(m), m.RaftAddr, orDash(m.HTTPAddr), applied(m), lastContact(m))
			if m.Problem != "" {
				_, _ = fmt.Fprint(table, "\t"+m.Problem)
			}
			_, _ = fmt.Fprintln(table)
		}
	}
	for _, m := range overview.Leftover {
		_, _ = fmt.Fprintf(table, "-\t%s\tnot finished\t%s\t%s\t-\t-\n", m.ID, m.RaftAddr, orDash(m.HTTPAddr))
	}
	err := table.Flush()
	switch {
	case err != nil:
	case overview.Recovery != nil:
		_, err = fmt.Fprintln(out, toCome(overview.Recovery))
	case len(overview.Awaited) > 0:
		_, err = fmt.Fprintf(out, "there is no leader until these have gone on without the lost members as well: %s\n"+
			"start each of them again, or give it up too if it does not come back (codeq cluster remove <id> --force)\n", strings.Join(overview.Awaited, ", "))
	}
	return err
}

// toCome says what a node does when it starts the next time.
func toCome(r *membership.Planned) string {
	with := "alone"
	if others := slices.DeleteFunc(slices.Clone(r.Stay), func(id string) bool { return id == r.Restart }); len(others) > 0 {
		with = "with " + strings.Join(others, ", ")
	}
	return fmt.Sprintf("%s goes on %s when it starts the next time and leaves %s behind, which must never come back with the old data directory",
		r.Restart, with, strings.Join(r.Lost, ", "))
}

func role(m membership.MemberOverview) string {
	if m.Leader {
		return "leader"
	}
	return string(m.Suffrage)
}

func applied(m membership.MemberOverview) string {
	if m.AppliedIndex == nil {
		return "-"
	}
	return strconv.FormatUint(*m.AppliedIndex, 10)
}

func lastContact(m membership.MemberOverview) string {
	if m.LastContactMs == nil {
		return "-"
	}
	return (time.Duration(*m.LastContactMs) * time.Millisecond).String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
