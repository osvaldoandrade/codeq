package server

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/memberaddr"
	"github.com/osvaldoandrade/codeq/internal/peerversion"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// A node was told to go on without node-2 and starts again. It does not when
// anything shows that the quorum was not lost, and forgets the order then. An
// order it cannot carry out stays, and the start fails before it begins with it.
func TestAPlannedRecoveryIsCheckedAgain(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	// The store of the test has no log: its group ends at entry zero, and node-1
	// has no vote there.
	planned := func(last uint64) membership.Recovery {
		return membership.Recovery{Lost: []string{"node-2"}, Ends: []membership.Entry{{Index: last}}, At: time.Now()}
	}
	const noVote = "node-1 has no vote in one of the groups"
	for name, tc := range map[string]struct {
		plan membership.Recovery
		says string // the lost node on GET /version, if it is there
		void string // the reason in the log
		err  string
	}{
		"there is none":             {says: `{"nodeId":"node-2","clusterId":"c"}`},
		"the log has moved on":      {plan: planned(5), void: "a leader has written to the log since"},
		"the lost node is there":    {plan: planned(0), says: `{"nodeId":"node-2","clusterId":"c"}`, void: "node-2 answers"},
		"the lost node has no name": {plan: planned(0), says: `{"version":"0.6.0"}`, void: "node-2 answers"},
		"it cannot be carried out":  {plan: planned(0), err: noVote},
		"another one has answered":  {plan: planned(0), says: `{"nodeId":"node-9","clusterId":"c"}`, err: noVote},
		"it is there without data":  {plan: planned(0), says: `{"nodeId":"node-2"}`, err: noVote},
		"node-1 was left behind":    {plan: planned(0), says: `{"nodeId":"node-2","clusterId":"c","losses":["node-1"],"stayed":["node-2"]}`, err: "node-2 has gone on without node-1"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			if len(tc.plan.Lost) > 0 {
				if err := datadir.PlanRecovery(db.Raw(), tc.plan); err != nil {
					t.Fatal(err)
				}
			}
			addr := down.URL
			if tc.says != "" {
				addr = nodeThatSays(t, tc.says)
			}
			cfg := &config.Config{Raft: config.RaftConfig{Enabled: true, SelfID: "node-1", PeerHTTPAddrs: map[string]string{"node-2": addr}}}
			directory := memberaddr.New(func() (map[string]membership.Member, error) { return nil, nil }, cfg.Raft.PeerHTTPAddrs, logger)
			rt := &pebbleRuntime{
				cfg: cfg, pc: pebbleConfig{Path: t.TempDir(), NumShards: 1}, logger: logger, bgCtx: t.Context(), directory: directory,
				peers: peerversion.New(directory.Of, nil), dbs: []*pebblestore.DB{db},
				member: newClusterMember(cfg, "c", clusterversion.NewGate(), nil, logger),
			}
			peers, err := rt.checkPeers()
			if err != nil {
				t.Fatal(err)
			}
			err = rt.openHistory(rt.raftConfigs(1), peers)
			if (err != nil) != (tc.err != "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("error = %v, want %q", err, tc.err)
			}
			if said := strings.Contains(logs.String(), eventRecoveryVoid); said != (tc.void != "") || !strings.Contains(logs.String(), tc.void) {
				t.Errorf("the log has %q, want %q", logs.String(), tc.void)
			}
			if left, err := datadir.Recovery(db.Raw()); err != nil || (len(left.Lost) > 0) != (tc.err != "") {
				t.Errorf("the order that is left: %+v, %v", left, err)
			}
			if h, err := datadir.History(db.Raw()); err != nil || h.Phase != "" || h.Losses != nil {
				t.Errorf("the node has begun: %+v, %v", h, err)
			}
		})
	}
}

// nodeThatSays answers every request with the same body.
func nodeThatSays(t *testing.T, version string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, version) }))
	t.Cleanup(srv.Close)
	return srv.URL
}
