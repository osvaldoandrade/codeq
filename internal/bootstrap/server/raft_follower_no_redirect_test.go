package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/static"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// TestRaft_FollowerForwardsInsteadOf307 replaces the former 307 test. It
// verifies that a follower never answers 307 and instead forwards the write
// to the leader's configured HTTP URL (platform ADR-0022 C1.5).
//
// Single-shard 3-node setup so the test can pre-grab a known leader
// and a known follower without race.
func TestRaft_FollowerForwardsInsteadOf307(t *testing.T) {
	ports := pickThreeFreePorts(t)
	peers := map[string]string{
		"node-1": "127.0.0.1:" + ports[0],
		"node-2": "127.0.0.1:" + ports[1],
		"node-3": "127.0.0.1:" + ports[2],
	}

	// Start the apps. node-1 bootstraps; node-2 and node-3 follow.
	// We need their HTTP URLs to fill PeerHTTPAddrs — created BEFORE
	// the apps so each app's config can reference the others.
	srvs := make([]*httptest.Server, 3)
	apps := make([]*Application, 3)
	httpAddrs := make(map[string]string)

	// Pre-listen on the HTTP ports via httptest's port-picking, then
	// reuse: build httptest.NewUnstartedServer, learn its URL, build
	// PeerHTTPAddrs, then start. The trick — httptest.NewUnstartedServer
	// needs a Handler at construction but we don't have one yet
	// (Application engine is built inside startup). So: start with a
	// placeholder, learn the URL, then swap.
	ids := []string{"node-1", "node-2", "node-3"}
	for i, id := range ids {
		s := httptest.NewUnstartedServer(&fwdNode{id: id})
		s.Start()
		httpAddrs[id] = s.URL
		srvs[i] = s
	}
	t.Cleanup(func() {
		for _, s := range srvs {
			if s != nil {
				s.Close()
			}
		}
		for _, a := range apps {
			if a != nil && a.TracingShutdown != nil {
				_ = a.TracingShutdown(context.Background())
			}
		}
	})

	// Start the apps. Followers first to be listening before
	// bootstrapper dials.
	for i, id := range []string{"node-2", "node-3", "node-1"} {
		// Map id back to index in ids/peers/srvs.
		var origIdx int
		for k, v := range ids {
			if v == id {
				origIdx = k
				break
			}
		}
		bootstrap := id == "node-1"
		_ = i
		app, err := newRaftAppFor307(t, id, peers, httpAddrs, bootstrap)
		if err != nil {
			t.Fatalf("[%s] NewApplication: %v", id, err)
		}
		SetupMappings(app)
		// So far the server answers 404, also to the nodes that run already
		// and ask their peers. From here on it answers for the application.
		srvs[origIdx].Config.Handler.(*fwdNode).handler.Store(openapi.Check(t, app.Engine))
		apps[origIdx] = app
	}

	// Wait until any node accepts a write — at that point its raft
	// group has elected.
	deadline := time.Now().Add(wait.DefaultTimeout)
	leader := -1
	for time.Now().Before(deadline) {
		for i := range ids {
			if probeWrite(srvs[i].URL) == http.StatusAccepted {
				leader = i
				break
			}
		}
		if leader >= 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if leader < 0 {
		t.Fatalf("no leader emerged within %s", wait.DefaultTimeout)
	}
	t.Logf("leader is %s", ids[leader])

	// Pick a follower deterministically. Two nodes are enough to confirm the write, so
	// this one may not have heard of its cluster yet. Until then it refuses requests.
	follower := (leader + 1) % len(ids)
	wait.Until(t, wait.DefaultTimeout, ids[follower]+" to be a member", func() bool { return apps[follower].CheckServing() == nil })
	t.Logf("follower: %s", ids[follower])

	// Send a write to the follower WITHOUT following redirects. Since
	// platform ADR-0022 C1.5 the follower forwards in-process, so the
	// client gets the leader's 202 directly and never a 307.
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 3 * time.Second,
	}
	body := `{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":5}`
	req, _ := http.NewRequest(http.MethodPost, srvs[follower].URL+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST to follower: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected the leader's 202 through the follower, got %d", resp.StatusCode)
	}
	if location := resp.Header.Get("Location"); location != "" {
		t.Fatalf("follower leaked a redirect Location %q", location)
	}
}

func probeWrite(serverURL string) int {
	body := `{"command":"GENERATE_MASTER","payload":{"probe":true},"priority":5}`
	req, _ := http.NewRequest(http.MethodPost, serverURL+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{
		Timeout: 500 * time.Millisecond,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func newRaftAppFor307(t *testing.T, id string, peers, httpAddrs map[string]string, bootstrap bool) (*Application, error) {
	t.Helper()
	pcfg := raftStorage(t.TempDir()+"/pebble", 1, false)
	cfg := &config.Config{
		Port:                            0,
		Timezone:                        "UTC",
		LogLevel:                        "error",
		LogFormat:                       "json",
		Env:                             "dev",
		DefaultLeaseSeconds:             60,
		RequeueInspectLimit:             50,
		LocalArtifactsDir:               t.TempDir(),
		MaxAttemptsDefault:              5,
		BackoffPolicy:                   "fixed",
		BackoffBaseSeconds:              1,
		BackoffMaxSeconds:               3,
		WebhookHmacSecret:               "secret",
		WorkerAudience:                  "codeq-worker",
		ResultWebhookMaxAttempts:        1,
		ResultWebhookBaseBackoffSeconds: 1,
		ResultWebhookMaxBackoffSeconds:  2,
		ProducerAuthProvider:            "static",
		ProducerAuthConfig:              json.RawMessage(`{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`),
		WorkerAuthProvider:              "static",
		WorkerAuthConfig:                json.RawMessage(`{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`),
		PersistenceProvider:             "pebble",
		PersistenceConfig:               pcfg,
		Raft: config.RaftConfig{
			Enabled:             true,
			SelfID:              id,
			BindAddr:            peers[id],
			Bootstrap:           bootstrap,
			Peers:               peers,
			PeerHTTPAddrs:       httpAddrs,
			CommitMS:            10,
			ApplyTimeoutSeconds: 3,
		},
	}
	steadyTimeouts(&cfg.Raft)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return NewApplication(cfg)
}
