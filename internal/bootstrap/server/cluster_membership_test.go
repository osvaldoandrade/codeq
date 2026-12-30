package server

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/memberaddr"
	"github.com/osvaldoandrade/codeq/internal/peerreport"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// A node looks at itself every second. What it is goes to the log once, and
// something it was for less than two looks does not. The command that adds it is
// there when the cluster takes the node.
func TestTheLogSaysWhatANodeIsOnce(t *testing.T) {
	const addCommand = "codeq cluster add node-4"
	var logs bytes.Buffer
	l := &standingLog{logger: slog.New(slog.NewTextHandler(&logs, nil)), addCommand: addCommand, said: membership.Voter, before: membership.NotAdded}
	for _, step := range []struct {
		sees []membership.Standing
		says []string // of the lines it writes
		adds bool
	}{
		{[]membership.Standing{membership.NotContacted, membership.NotContacted}, []string{"start it with raft.join"}, false},
		{[]membership.Standing{membership.NotAdded, membership.NotAdded}, []string{"serves no requests until an operator adds it"}, true},
		{[]membership.Standing{membership.Removed, membership.NonVoter}, nil, false}, // a snapshot from before it was added
		{[]membership.Standing{membership.NonVoter, membership.NonVoter}, []string{"has no vote in its cluster"}, false},
		{[]membership.Standing{membership.Voter, membership.Voter, membership.Voter}, []string{"is a member of the cluster now"}, false},
		{[]membership.Standing{membership.Removed, membership.Removed, membership.Removed}, []string{"it was removed"}, true},
	} {
		logs.Reset()
		for _, standing := range step.sees {
			l.look(standing)
		}
		lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
		if logs.Len() == 0 {
			lines = nil
		}
		if len(lines) != len(step.says) || len(lines) > 0 && !strings.Contains(lines[0], step.says[0]) {
			t.Errorf("after %v the log says %q, want one line with %q", step.sees, lines, step.says)
		}
		if strings.Contains(logs.String(), addCommand) != step.adds {
			t.Errorf("after %v the log says %q, want the command that adds the node: %t", step.sees, lines, step.adds)
		}
	}
	// A member at the start has nothing to say.
	logs.Reset()
	l = &standingLog{logger: slog.New(slog.NewTextHandler(&logs, nil)), said: membership.Voter, before: membership.Voter}
	l.look(membership.Voter)
	if logs.Len() != 0 {
		t.Errorf("a member logs %q", logs.String())
	}
}

// A node that was removed asks the clients on its streams to leave, and those that still
// come. Once it is a member again they may stay.
func TestTheStreamsOfARemovedNode(t *testing.T) {
	rt, workers := &pebbleRuntime{cfg: &config.Config{}}, &grpcServerHandle{notice: drain.NewNotice()}
	open := func() (leaves func() bool) {
		stream, _ := workers.notice.Join()
		return func() bool {
			select {
			case <-stream.Given():
				return true
			default:
				return false
			}
		}
	}
	early := open()
	for _, step := range []struct {
		is     membership.Standing
		leaves bool
	}{{membership.NonVoter, false}, {membership.Removed, true}, {membership.NonVoter, true}, {membership.Voter, false}} {
		rt.endStreamsOfARemovedNode(step.is, []*grpcServerHandle{workers, nil}) // it has no stream for producers
		if late := open(); late() != step.leaves {
			t.Errorf("a stream that opens when the node is %s has to leave: %t, want %t", step.is, late(), step.leaves)
		}
		if step.is == membership.Removed && !early() {
			t.Error("the stream that was open may stay at a node that was removed")
		}
	}
}

func TestPeersThatAreNotTheMembers(t *testing.T) {
	t.Parallel()
	members := []raftpkg.Member{{ID: "n1", Addr: "host-1:7000"}, {ID: "n2", Addr: "host-2:7000"}, {ID: "n4", Addr: "host-4:7000"}}
	for name, tc := range map[string]struct {
		peers map[string]string
		want  []string
	}{
		"the members":           {map[string]string{"n1": "host-1:7000", "n2": "HOST-2:7000", "n4": "host-4:7000"}, nil},
		"none":                  {nil, nil},
		"a node by itself":      {map[string]string{"n4": "host-4:7000"}, nil},
		"a node that has moved": {map[string]string{"n4": "host-9:7000"}, []string{"n4 is a member with the address host-4:7000, not host-9:7000"}},
		"the list of the day the cluster was formed": {
			map[string]string{"n1": "host-1:7000", "n2": "host-2:7000", "n3": "host-3:7000"},
			[]string{"n3 is not a member", "n4 is a member and not in raft.peers"},
		},
	} {
		if got := peerDifferences(tc.peers, members); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A node that is to join asks the members first, so a build with another data
// format than their cluster says so when it starts and not when somebody adds it.
func TestAJoiningNodeAsksTheMembersWhetherItCanRun(t *testing.T) {
	const ours, theirs = "a5f2c1f0-0000-4000-8000-000000000001", "b7e3d2a1-0000-4000-8000-000000000002"
	member := func(cluster string, format int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"nodeId":"n1","clusterId":%q,"dataFormatVersion":%d}`, cluster, format)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	const same = datadir.FormatVersion
	for name, tc := range map[string]struct {
		own     string
		join    []string
		refused any // the type of the error, or nil
		warned  bool
	}{
		"a cluster of its data format":     {join: []string{down.URL, member(theirs, same)}},
		"a cluster of a later data format": {join: []string{member(theirs, same), member(theirs, same+1)}, refused: new(*membership.FormatError)},
		"a cluster of an earlier one":      {join: []string{member(theirs, same-1)}, refused: new(*membership.FormatError)},
		"nobody answers":                   {join: []string{down.URL}, warned: true},
		"a node that waits itself":         {join: []string{member("", same)}, warned: true},
		"it was in another cluster":        {own: ours, join: []string{member(theirs, same)}, refused: new(*clusterid.ForeignClusterError)},
		"a member that starts again":       {own: ours, join: []string{member(ours, same)}},
		"a member that knows no join":      {own: ours},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			cfg := &config.Config{Raft: config.RaftConfig{Enabled: true, SelfID: "n4", Join: tc.join}}
			directory := memberaddr.New(func() (map[string]membership.Member, error) { return nil, nil }, nil, logger)
			rt := &pebbleRuntime{
				cfg: cfg, logger: logger, bgCtx: t.Context(), directory: directory, peers: peerreport.New(directory.Of, nil),
				member: newClusterMember(cfg, tc.own, nil, logger),
			}
			_, err := rt.checkPeers()
			if (err != nil) != (tc.refused != nil) || err != nil && !errors.As(err, tc.refused) {
				t.Fatalf("error = %v, want %T", err, tc.refused)
			}
			if warned := strings.Contains(logs.String(), "no member of raft.join has answered"); warned != tc.warned {
				t.Errorf("warned: %t, want %t\n%s", warned, tc.warned, logs.String())
			}
		})
	}
}
