package process

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// record is a line of the log in the format json.
type record struct {
	Level, Event, Setting, Msg string
}

// events returns the lines of the log that have an event whose name begins like this.
func (r *running) events(t *testing.T, prefix string) (found []record) {
	t.Helper()
	for _, line := range r.lines() {
		var said record
		if line != "" && json.Unmarshal([]byte(line), &said) == nil && strings.HasPrefix(said.Event, prefix) {
			found = append(found, said)
		}
	}
	return found
}

func TestDevelopmentShortcutWarnsOnceWhenOn(t *testing.T) {
	t.Parallel()
	said := func(env string, on bool) []record {
		cfg := basic(t)
		cfg.LogLevel, cfg.Env, cfg.DevAllowRoleHeader = "info", env, on
		r := start(t, cfg)
		r.Stop()
		return r.events(t, "codeq_dev_shortcut_enabled")
	}
	// Off, whatever the environment is called: nothing to announce.
	for _, env := range []string{"dev", "prod", ""} {
		if warnings := said(env, false); len(warnings) != 0 {
			t.Errorf("a warning was logged with the shortcut off in the environment %q: %+v", env, warnings)
		}
	}
	warnings := said("prod", true)
	if len(warnings) != 1 {
		t.Fatalf("%d warnings, want one: %+v", len(warnings), warnings)
	}
	if got := warnings[0]; got.Level != "WARN" || got.Setting != "devAllowRoleHeader" || !strings.Contains(got.Msg, "X-Role") {
		t.Errorf("warning %+v, want one about devAllowRoleHeader and the header X-Role", got)
	}
}

// A rate limit without one of its numbers limits nothing, and the log says so
// when the server starts.
func TestStartWarnsAboutARateLimitThatLimitsNothing(t *testing.T) {
	t.Parallel()
	cfg := basic(t)
	cfg.LogLevel = "info"
	cfg.RateLimit.Producer = node.RateLimitBucket{RequestsPerMinute: 600, BurstSize: 10}
	cfg.RateLimit.Worker.RequestsPerMinute = 600
	r := start(t, cfg)
	r.Stop()
	warnings := r.events(t, "codeq_rate_limit")
	if len(warnings) != 1 {
		t.Fatalf("the log has the warnings %+v, want one", warnings)
	}
	if got := warnings[0]; got.Level != "WARN" || got.Event != "codeq_rate_limit_incomplete" || got.Setting != "rateLimit.worker" {
		t.Errorf("warning %+v, want one about rateLimit.worker", got)
	}
}

// A Raft port that takes peers in plaintext stops the start, unless nobody else
// can reach it or the operator has said that it is meant to be so. The permissive
// mode is still announced at every start.
func TestAnOpenRaftPortIsRefusedOrAnnounced(t *testing.T) {
	t.Parallel()
	ca := pki.NewCA(t, "nodes")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "node-1"), ca)
	with := node.TLSListener{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA}
	for name, tc := range map[string]struct {
		host    string
		without bool // Raft is off
		allowed bool
		mode    string
		refused bool
		starts  bool // somebody can listen at this address here
		logged  string
	}{
		"without Raft":           {without: true, starts: true},
		"every interface":        {refused: true},
		"a wildcard":             {host: "[::]", refused: true},
		"one interface":          {host: "10.0.0.7", refused: true},
		"a name":                 {host: "codeq-0.codeq", refused: true},
		"loopback":               {host: "127.0.0.2"},
		"loopback over IPv6":     {host: "[::1]"},
		"loopback by name":       {host: "localhost"},
		"allowed":                {allowed: true, starts: true},
		"strict":                 {mode: "strict", starts: true},
		"permissive":             {mode: "permissive", starts: true, logged: "codeq_raft_tls_permissive"},
		"permissive and allowed": {mode: "permissive", allowed: true, starts: true, logged: "codeq_raft_tls_permissive"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := singleVoter(t)
			at := cfg.Raft.BindAddr
			cfg.LogLevel = "info"
			cfg.Raft.Enabled, cfg.Raft.AllowInsecure, cfg.Raft.BindAddr = !tc.without, tc.allowed, tc.host+":"+portOf(t, at)
			cfg.Raft.MuxEnabled = true // without it no node may listen on every interface
			if tc.mode != "" {
				cfg.TLS.Raft = node.TLSRaft{TLSListener: with, Mode: tc.mode}
			}
			_, stderr, status := validate(t, cfg)
			if (status == 1) != tc.refused || tc.refused && (!strings.HasPrefix(stderr, "[ERROR] raft.allowInsecure ") || !strings.Contains(stderr, `"`+cfg.Raft.BindAddr+`"`)) {
				t.Fatalf("exit status %d, errors:\n%s\nwant one about raft.allowInsecure and the address: %v", status, stderr, tc.refused)
			}
			if !tc.starts {
				return
			}
			r := start(t, cfg)
			warnings := r.events(t, "codeq_raft_")
			if tc.logged == "" && len(warnings) != 0 || tc.logged != "" && (len(warnings) != 1 || warnings[0].Event != tc.logged || warnings[0].Level != "WARN") {
				t.Errorf("logged %+v, want %q", warnings, tc.logged)
			}
		})
	}
}

// A node presents the certificate of its HTTP listener to the peers it calls.
// When they require one it has to be good for a client too, and the operator
// learns that it is not before the server starts.
func TestTheCertificateOfTheHTTPListenerIsShownToPeers(t *testing.T) {
	t.Parallel()
	ca := pki.NewCA(t, "cluster")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "node-1", pki.For(x509.ExtKeyUsageServerAuth)), ca)
	peers := func(scheme string) map[string]string {
		return map[string]string{"node-1": "https://node-1:8080", "node-2": scheme + "://node-2:8080"}
	}
	for name, tc := range map[string]struct {
		raft       bool
		peers      map[string]string
		clientAuth string
		refused    bool
	}{
		"peers require one":          {true, peers("https"), "require", true},
		"peers take one":             {true, peers("https"), "request", false},
		"peers are called without":   {true, peers("http"), "require", false},
		"no peer is called":          {true, nil, "require", false},
		"the server runs on its own": {false, peers("https"), "require", false},
	} {
		cfg := singleVoter(t)
		cfg.Raft.Enabled, cfg.Raft.PeerHTTPAddrs = tc.raft, tc.peers
		if tc.peers != nil {
			cfg.Raft.Peers["node-2"] = "127.0.0.1:7000"
		}
		cfg.TLS.HTTP = node.TLSListener{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: tc.clientAuth}
		_, stderr, status := validate(t, cfg)
		refused := status == 1 && strings.Contains(stderr, "tls.http.certFile") && strings.Contains(stderr, "certificate of a client")
		if refused != tc.refused || !tc.refused && (status != 0 || stderr != "") {
			t.Errorf("%s: exit status %d, errors %q, want refused = %v", name, status, stderr, tc.refused)
		}
	}
}

// Two shards that name different clusters were put together by hand.
func TestStoresOfDifferentClustersAreRefused(t *testing.T) {
	t.Parallel()
	const shards = 2
	paths, clusters := make([]string, 2), make([]string, 2)
	for i := range paths {
		paths[i] = filepath.Join(t.TempDir(), "pebble")
		r := start(t, inDirectory(t, paths[i], shards))
		clusters[i] = clusterOf(t, r)
		r.Stop()
	}
	mixed := suite.ShardDir(t, paths[0], 1)
	if err := os.RemoveAll(mixed); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(mixed, os.DirFS(suite.ShardDir(t, paths[1], 1))); err != nil {
		t.Fatal(err)
	}
	if said, want := refused(t, inDirectory(t, paths[0], shards)), "different clusters, shard 1 to "+clusters[1]; !strings.Contains(said, want) {
		t.Fatalf("the server says %s, want %q", said, want)
	}
}

// The answer for a path that the API does not have keeps the shape of every other error.
func TestAnUnknownRouteAnswersWithACode(t *testing.T) {
	t.Parallel()
	r := start(t, basic(t))
	// The document has no such operation, so the server is asked itself.
	for _, route := range [][2]string{{http.MethodGet, "/v1/codeq/no-such-route"}, {http.MethodPost, "/livez"}} {
		status, body, err := tryCall(route[0], "http://"+r.Address+route[1], producerToken, "")
		if want := `{"error":"not_found","message":"no such route"}`; err != nil || status != http.StatusNotFound || body != want {
			t.Errorf("%s: %d %s, %v; want 404 %s", route, status, body, err, want)
		}
	}
}

// Once the last worker or producer has left, a stop goes on, whatever else keeps the gRPC
// server from its end: a connection that never says a word, in plaintext or with TLS, or a
// stream that nobody tells to end. HTTP is what ends next.
func TestAStopWaitsForStreamsOnly(t *testing.T) {
	t.Parallel()
	ca := pki.NewCA(t, "ca")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "codeq"), ca)
	silent := func(t *testing.T, address string) {
		t.Helper()
		conn, err := net.Dial("tcp", address) //nolint:noctx // it is on this machine
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	for name, tc := range map[string]struct {
		secure bool
		holds  func(t *testing.T, address string)
	}{
		"nobody is there":              {holds: func(*testing.T, string) {}},
		"a silent connection":          {holds: silent},
		"a silent connection with TLS": {secure: true, holds: silent},
		"a stream that nobody tells": {holds: func(t *testing.T, address string) {
			t.Helper()
			if err := watch(t.Context(), dialStream(t, address)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := basic(t)
			cfg.WorkerStreamAddr = node.Addresses(t, 1)[0]
			if tc.secure {
				cfg.TLS.WorkerStream = node.TLSListener{CertFile: files.Cert, KeyFile: files.Key}
			}
			r := start(t, cfg)
			wait.Listening(t, cfg.WorkerStreamAddr)
			tc.holds(t, cfg.WorkerStreamAddr)
			began := time.Now()
			r.Send(syscall.SIGTERM)
			// A handshake has ten seconds, and the workers have fifteen.
			wait.Until(t, runTimeout, "the server to accept no more requests", func() bool { return refusesConnections(r.Address) })
			if took := time.Since(began); took > 7*time.Second {
				t.Errorf("the stop went on after %s", took)
			}
			if status := r.Wait(); status != 0 {
				t.Errorf("the server ends with %d\n%s", status, r.Log())
			}
		})
	}
}

func dialStream(t *testing.T, address string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// watch opens a stream that stays open until ctx ends, and returns once the server has answered.
func watch(ctx context.Context, conn *grpc.ClientConn) error {
	stream, err := healthgrpc.NewHealthClient(conn).Watch(ctx, &healthgrpc.HealthCheckRequest{})
	if err != nil {
		return err
	}
	_, err = stream.Recv()
	return err
}

// TestOneMoreStreamWaitsForItsTurn: a connection has a limit for its streams, and
// the client keeps to it.
func TestOneMoreStreamWaitsForItsTurn(t *testing.T) {
	t.Parallel()
	const most = 1000
	cfg := basic(t)
	cfg.WorkerStreamAddr = node.Addresses(t, 1)[0]
	start(t, cfg)
	wait.Listening(t, cfg.WorkerStreamAddr)
	conn := dialStream(t, cfg.WorkerStreamAddr)
	first, end := context.WithCancel(t.Context())
	defer end()
	for i := range most {
		ctx := t.Context()
		if i == 0 {
			ctx = first
		}
		if err := watch(ctx, conn); err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
	}
	for _, turn := range []struct {
		when   string
		within time.Duration
		want   codes.Code
	}{{"while all streams are open", time.Second, codes.DeadlineExceeded}, {"after one has ended", runTimeout, codes.OK}} {
		ctx, cancel := context.WithTimeout(t.Context(), turn.within)
		if err := watch(ctx, conn); status.Code(err) != turn.want {
			t.Errorf("one more stream %s: %v, want %s", turn.when, err, turn.want)
		}
		defer cancel()
		end()
	}
}
