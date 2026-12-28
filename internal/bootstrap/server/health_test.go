package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

type fakeShard struct{ err error }

func (s fakeShard) Health(context.Context) error { return s.err }

// fakeGroup is one Raft group as the local node sees it.
type fakeGroup struct {
	leading              bool
	leaderID, leaderAddr string
}

func (g fakeGroup) IsLeader() bool                { return g.leading }
func (g fakeGroup) SelfID() string                { return "node-1" }
func (g fakeGroup) BindAddr() string              { return "127.0.0.1:7000" }
func (g fakeGroup) LeaderInfo() (string, string)  { return g.leaderID, g.leaderAddr }
func (g fakeGroup) LeaderHTTPAddr() string        { return "" }
func (g fakeGroup) Standing() membership.Standing { return membership.Voter }

func TestStorageCheckNeedsEveryShard(t *testing.T) {
	t.Parallel()
	if err := storageCheck([]shardHealth{fakeShard{}, fakeShard{}})(t.Context()); err != nil {
		t.Fatalf("two healthy shards: %v", err)
	}

	cause := errors.New("input/output error")
	err := storageCheck([]shardHealth{fakeShard{}, fakeShard{err: cause}, fakeShard{err: cause}})(t.Context())
	if !errors.Is(err, cause) {
		t.Fatalf("error = %v, want it to wrap the shard's error", err)
	}
	for _, shard := range []string{"pebble shard 1", "pebble shard 2"} {
		if !strings.Contains(err.Error(), shard) {
			t.Errorf("error %q does not name %s", err, shard)
		}
	}
	if strings.Contains(err.Error(), "pebble shard 0") {
		t.Errorf("error %q names the healthy shard", err)
	}
}

func TestRaftCheckNeedsALeaderForEveryGroup(t *testing.T) {
	t.Parallel()
	var (
		leader        = fakeGroup{leading: true, leaderID: "node-1", leaderAddr: "127.0.0.1:7000"}
		justElected   = fakeGroup{leading: true}
		follower      = fakeGroup{leaderID: "node-2", leaderAddr: "127.0.0.1:7001"}
		oldProtocol   = fakeGroup{leaderAddr: "127.0.0.1:7001"}
		withoutLeader = fakeGroup{}
	)
	ready := map[string][]RaftGroupStatus{
		"a leader":                               {leader},
		"a leader that LeaderInfo does not name": {justElected},
		"a follower that knows its leader":       {follower},
		"a leader known by address only":         {oldProtocol},
		"leader of one group, follower of two":   {leader, follower, follower},
	}
	for name, groups := range ready {
		if err := raftCheck(groups)(t.Context()); err != nil {
			t.Errorf("%s: %v, want ready", name, err)
		}
	}

	err := raftCheck([]RaftGroupStatus{leader, withoutLeader, follower, withoutLeader})(t.Context())
	if !errors.Is(err, errNoRaftLeader) {
		t.Fatalf("error = %v, want errNoRaftLeader", err)
	}
	for _, shard := range []string{"raft shard 1", "raft shard 3"} {
		if !strings.Contains(err.Error(), shard) {
			t.Errorf("error %q does not name %s", err, shard)
		}
	}
	for _, shard := range []string{"raft shard 0", "raft shard 2"} {
		if strings.Contains(err.Error(), shard) {
			t.Errorf("error %q names %s, which has a leader", err, shard)
		}
	}
}

// SetupMappings accepts an Application assembled by hand (the deprecated
// pkg/app aliases allow it); its probes must answer, not panic.
func TestHealthRoutesWorkWithoutAReadinessState(t *testing.T) {
	t.Parallel()
	app := &Application{Engine: gin.New()}
	registerHealth(app)

	for path, want := range map[string]int{"/livez": http.StatusOK, "/readyz": http.StatusOK, "/healthz": http.StatusOK, "/version": http.StatusOK} {
		response := httptest.NewRecorder()
		app.Engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != want {
			t.Errorf("GET %s = %d %s, want %d", path, response.Code, response.Body.String(), want)
		}
	}
}
