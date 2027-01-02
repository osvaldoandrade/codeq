package cluster

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// In these tests one node is real, and the others only say what they are.

const other = "b7e3d2a1-0000-4000-8000-000000000002" // a cluster that the node is not in

// standIn answers GET /version as a node of a cluster whose build has a data format.
func standIn(t *testing.T, cluster string, format int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"clusterId":%q,"dataFormatVersion":%d}`, cluster, format)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// away is the address of a node that does not run.
func away(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL
}

// voter is a node that forms a cluster of its own, which it does not do before it starts.
func voter(t *testing.T) *node.Settings {
	t.Helper()
	settings := node.Basic(t.TempDir())
	settings.LogLevel = "warn"
	settings.Raft = node.RaftSettings{
		Enabled: true, SelfID: "node-1", BindAddr: node.Addresses(t, 1)[0], Bootstrap: true, CommitMS: 10, ApplyTimeoutSeconds: 3,
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50,
	}
	return settings
}

// formed has a node form a cluster, stops it, and returns what it has said about itself.
func formed(t *testing.T, settings *node.Settings) (report node.Report) {
	t.Helper()
	n := suite.StartWith(t, settings)
	wait.Until(t, wait.DefaultTimeout, "the cluster to get its record", func() bool {
		report = n.Report()
		return report.Formed && report.ClusterID != ""
	})
	n.Stop()
	return report
}

// dataFormat returns the format of the data that the server reads and writes.
func dataFormat(t *testing.T) int {
	t.Helper()
	n := suite.StartWith(t, node.Basic(t.TempDir()))
	defer n.Stop()
	return n.Report().DataFormat
}

// expectStart starts a node, and fails unless it ends with an error that says why, or serves if
// that is nothing. Its log has to have a text, or not.
func expectStart(t *testing.T, settings *node.Settings, why, text string, logged bool) {
	t.Helper()
	n := node.Configured(t, settings)
	err := n.Begin()
	var ended *node.EndedError
	switch {
	case why == "" && err != nil:
		t.Fatalf("refused: %v", err)
	case why != "" && (!errors.As(err, &ended) || ended.Status != 1 || !strings.Contains(ended.Log, why)):
		t.Fatalf("error = %v, want a refusal that says %q", err, why)
	}
	if said := strings.Contains(n.Log(), text); said != logged {
		t.Errorf("the log says %q: %t, want %t\n%s", text, said, logged, n.Log())
	}
}

// A starting node asks its peers which cluster they are. Only an answer that
// names another cluster, with no peer in its own, keeps it from starting: a
// wrong node among the peers must not stop the right ones.
func TestAStartingNodeComparesClustersWithItsPeers(t *testing.T) {
	t.Parallel()
	const own = "its own"
	for name, tc := range map[string]struct {
		fresh   bool // the node has no cluster
		peers   []string
		refused string // the peer named in the refusal
		logged  bool
	}{
		"nobody answers":             {peers: []string{"", ""}},
		"no peer has a cluster yet":  {peers: []string{"none", ""}},
		"the same cluster":           {peers: []string{own, ""}},
		"another cluster":            {peers: []string{other, other}, refused: "node-2"},
		"the only answer is foreign": {peers: []string{"", other}, refused: "node-3"},
		"one stray among the peers":  {peers: []string{own, other}, logged: true},
		"this node has no cluster":   {fresh: true, peers: []string{other, other}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			settings, report := voter(t), node.Report{DataFormat: dataFormat(t)}
			if !tc.fresh {
				report = formed(t, settings)
			}
			settings.Raft.PeerHTTPAddrs = map[string]string{}
			settings.Raft.Peers = map[string]string{"node-1": settings.Raft.BindAddr}
			for i, cluster := range tc.peers {
				id, at := fmt.Sprintf("node-%d", i+2), ""
				switch cluster {
				case "":
					at = away(t)
				case "none":
					at = standIn(t, "", report.DataFormat)
				case own:
					at = standIn(t, report.ClusterID, report.DataFormat)
				default:
					at = standIn(t, cluster, report.DataFormat)
				}
				settings.Raft.PeerHTTPAddrs[id], settings.Raft.Peers[id] = at, node.Addresses(t, 1)[0]
			}
			why := ""
			if tc.refused != "" {
				why = fmt.Sprintf("the data directory belongs to cluster %s and peer %s is cluster %s", report.ClusterID, tc.refused, other)
			}
			expectStart(t, settings, why, "another does not", tc.logged)
		})
	}
}

// A node that is to join asks the members first, so a build with another data
// format than their cluster says so when it starts and not when somebody adds it.
func TestAJoiningNodeAsksTheMembersWhetherItCanRun(t *testing.T) {
	t.Parallel()
	same := dataFormat(t)
	formats := func(theirs int) string {
		return fmt.Sprintf("its build reads and writes data format %d and this one %d", theirs, same)
	}
	for name, tc := range map[string]struct {
		member  bool // the node is in a cluster
		join    func(t *testing.T, own string) []string
		refused string
		warned  bool
	}{
		"a cluster of its data format": {join: func(t *testing.T, _ string) []string {
			return []string{away(t), standIn(t, other, same)}
		}},
		"a cluster of a later data format": {join: func(t *testing.T, _ string) []string {
			return []string{standIn(t, other, same), standIn(t, other, same+1)}
		}, refused: formats(same + 1)},
		"a cluster of an earlier one": {join: func(t *testing.T, _ string) []string {
			return []string{standIn(t, other, same-1)}
		}, refused: formats(same - 1)},
		"nobody answers": {join: func(t *testing.T, _ string) []string {
			return []string{away(t)}
		}, warned: true},
		"a node that waits itself": {join: func(t *testing.T, _ string) []string {
			return []string{standIn(t, "", same)}
		}, warned: true},
		"it was in another cluster": {member: true, join: func(t *testing.T, _ string) []string {
			return []string{standIn(t, other, same)}
		}, refused: "is cluster " + other},
		"a member that starts again": {member: true, join: func(t *testing.T, own string) []string {
			return []string{standIn(t, own, same)}
		}},
		"a member that knows no join": {member: true, join: func(*testing.T, string) []string { return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			settings, own := voter(t), ""
			if tc.member {
				own = formed(t, settings).ClusterID
			}
			settings.Raft.Bootstrap = false
			settings.Raft.Join = tc.join(t, own)
			expectStart(t, settings, tc.refused, "no member of raft.join has answered", tc.warned)
		})
	}
}

// A node that has no address of the others cannot ask them. It starts as it is told,
// and the log says what to do if it was a member before.
func TestANodeWithoutAddressesStartsWithAWarning(t *testing.T) {
	t.Parallel()
	const warning = "cannot ask all others"
	for name, tc := range map[string]struct {
		knows   []string
		missing []string
		asks    bool
	}{
		"nobody":   {missing: []string{"node-2", "node-3"}},
		"some":     {knows: []string{"node-2"}, missing: []string{"node-3"}, asks: true},
		"everyone": {knows: []string{"node-2", "node-3"}, asks: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			settings, addresses := voter(t), node.Addresses(t, 2)
			settings.Raft.Peers = map[string]string{"node-1": settings.Raft.BindAddr, "node-2": addresses[0], "node-3": addresses[1]}
			settings.Raft.PeerHTTPAddrs = map[string]string{}
			for _, id := range tc.knows {
				settings.Raft.PeerHTTPAddrs[id] = away(t)
			}
			n := suite.Launched(t, settings)
			line := ""
			for said := range strings.Lines(n.Log()) {
				if strings.Contains(said, warning) {
					line = said
				}
			}
			if (line != "") != (len(tc.missing) > 0) {
				t.Errorf("the log says %q, want a warning about %q", n.Log(), tc.missing)
			}
			for _, id := range []string{"node-2", "node-3"} {
				if named := strings.Contains(line, `"`+id+`"`); named != slices.Contains(tc.missing, id) {
					t.Errorf("the warning is %q, want it to be about %q", line, tc.missing)
				}
			}
			// A node that asks says so, and one that does not begins on its own.
			member := &suite.Member{Node: n, ID: "node-1"}
			wait.Until(t, wait.DefaultTimeout, fmt.Sprintf("the node to ask the others: %t", tc.asks), func() bool {
				why := unfit(t, member)
				return strings.Contains(why, "asks the others whether it was a member before") == tc.asks && (tc.asks || n.Report().Formed || why == "")
			})
		})
	}
}
