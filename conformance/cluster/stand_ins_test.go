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
	srv := httptest.NewServer(reports(cluster, format))
	t.Cleanup(srv.Close)
	return srv.URL
}

func reports(cluster string, format int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"clusterId":%q,"dataFormatVersion":%d}`, cluster, format)
	})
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
	wait.Until(t, suite.Patience, "the cluster to get its record", func() bool {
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
	expectBegun(t, n, n.Begin(), why, text, logged)
}

// expectBegun is expectStart for a node that was started. err is what has come of that.
func expectBegun(t *testing.T, n *node.Node, err error, why, text string, logged bool) {
	t.Helper()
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
	node.Parallel(t)
	c := newMemberCluster(t, 1, func(cfg *node.Settings) { cfg.LogLevel = "warn" })
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	// Nobody has a record before a member is added. Then each has one, with its address.
	four := c.newcomer("node-4", nil)
	c.add(one, four)
	c.remove(one, four.ID)
	c.waitHeld([]*suite.Member{one}, c.Nodes)
	report := one.Report()
	for _, n := range []*suite.Member{one, two, three, four} {
		n.Stop()
	}

	// The node itself is at an address that answers for another cluster, and would be a peer like
	// that if the node asked itself. Each case uses both sources of an address: node-3 has a
	// member record alone. node-2 is in the setting, which counts for more than its
	// record: nobody answers where that says.
	two.Unplug()
	const own, none = "its own", "none"
	for name, tc := range map[string]struct {
		two, three string // who answers there, if somebody does
		refused    string // the peer named in the refusal
		logged     bool
	}{
		"nobody answers":             {},
		"no peer has a cluster yet":  {two: none},
		"the same cluster":           {two: own},
		"another cluster":            {two: other, three: other, refused: two.ID},
		"the only answer is foreign": {three: other, refused: three.ID},
		"one stray among the peers":  {two: own, three: other, logged: true},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := map[string]string{none: "", own: report.ClusterID, other: other}
			addrs := map[string]string{one.ID: standIn(t, other, report.DataFormat), two.ID: away(t)}
			if tc.two != "" {
				addrs[two.ID] = standIn(t, cluster[tc.two], report.DataFormat)
			}
			three.Unplug()
			if tc.three != "" {
				three.WhileDown(reports(cluster[tc.three], report.DataFormat))
			}
			why := ""
			if tc.refused != "" {
				why = fmt.Sprintf("the data directory belongs to cluster %s and peer %s is cluster %s", report.ClusterID, tc.refused, other)
			}
			err := c.TryStart(one, c.configured(one, func(cfg *node.Settings) { cfg.Raft.PeerHTTPAddrs = addrs }))
			defer one.Stop()
			expectBegun(t, one.Node, err, why, "another does not", tc.logged)
		})
	}
	t.Run("this node has no cluster", func(t *testing.T) {
		settings, foreign := voter(t), standIn(t, other, report.DataFormat)
		settings.Raft.PeerHTTPAddrs = map[string]string{one.ID: foreign, two.ID: foreign, three.ID: foreign}
		settings.Raft.Peers = suite.Peers(t)
		settings.Raft.Peers[one.ID] = settings.Raft.BindAddr
		expectStart(t, settings, "", "another does not", false)
	})
}

// A node that is to join asks the members first, so a build with another data
// format than their cluster says so when it starts and not when somebody adds it.
func TestAJoiningNodeAsksTheMembersWhetherItCanRun(t *testing.T) {
	t.Parallel()
	same := dataFormat(t)
	formats := func(theirs int) string {
		return fmt.Sprintf("its build reads and writes data format %d and this one %d", theirs, same)
	}
	const own = "its own"
	type peer struct {
		cluster string
		later   int // than the data format of this build
		away    bool
	}
	for name, tc := range map[string]struct {
		member  bool // the node is in a cluster
		join    []peer
		refused string
		warned  bool
	}{
		"a cluster of its data format":     {join: []peer{{away: true}, {cluster: other}}},
		"a cluster of a later data format": {join: []peer{{cluster: other}, {cluster: other, later: 1}}, refused: formats(same + 1)},
		"a cluster of an earlier one":      {join: []peer{{cluster: other, later: -1}}, refused: formats(same - 1)},
		"nobody answers":                   {join: []peer{{away: true}}, warned: true},
		"a node that waits itself":         {join: []peer{{}}, warned: true},
		"it was in another cluster":        {member: true, join: []peer{{cluster: other}}, refused: "is cluster " + other},
		"a member that starts again":       {member: true, join: []peer{{cluster: own}}},
		"a member that knows no join":      {member: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			settings, cluster := voter(t), ""
			if tc.member {
				cluster = formed(t, settings).ClusterID
			}
			settings.Raft.Bootstrap = false
			for _, one := range tc.join {
				switch {
				case one.away:
					settings.Raft.Join = append(settings.Raft.Join, away(t))
				case one.cluster == own:
					settings.Raft.Join = append(settings.Raft.Join, standIn(t, cluster, same))
				default:
					settings.Raft.Join = append(settings.Raft.Join, standIn(t, one.cluster, same+one.later))
				}
			}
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
			wait.Until(t, suite.Patience, fmt.Sprintf("the node to ask the others: %t", tc.asks), func() bool {
				why := unfit(t, member)
				return strings.Contains(why, "asks the others whether it was a member before") == tc.asks && (tc.asks || n.Report().Formed || why == "")
			})
		})
	}
}
