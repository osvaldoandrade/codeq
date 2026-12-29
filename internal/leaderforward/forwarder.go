// Package leaderforward relays /v1/codeq write requests from a Raft follower
// to the current leader in-process (platform ADR-0022 C1.5).
//
// Before this package a follower answered writes with HTTP 307 to the
// leader's in-cluster RAFT_PEER_HTTP_ADDRS URL. Clients outside the cluster
// (workload clusters reaching CodeQ through the regional edge) cannot resolve
// that URL, so a follower now forwards the request itself:
//
//   - the target is accepted only when it is exactly the URL of another node
//     of the cluster, from its member record or from RAFT_PEER_HTTP_ADDRS;
//   - method, path, query, the buffered body, Authorization and the trace
//     context are preserved, and X-CodeQ-Forwarded: 1 is added;
//   - redirects are never followed and a 3xx answer is never relayed;
//   - a request that already carries X-CodeQ-Forwarded is never forwarded
//     again and gets 503 leader_unavailable with Retry-After: 1;
//   - a write that comes while there is no leader waits for the next one, for
//     two seconds at most, and then gets the same 503 (await.go);
//   - a node that has just won an election serves a write only once its store
//     holds what the previous leader committed, because handlers read a task
//     before they change it; if that fails the answer is the same 503;
//   - a failure after the request was fully sent is ambiguous (the leader
//     may have applied it): 504 leader_forward_timeout or 502
//     leader_forward_interrupted, never with Retry-After.
//
// Every answer of its own is written by internal/server/apierror.
//
// The header carries no authority. The leader re-runs authentication and
// every authorization rule. No client ever receives HTTP 307.
package leaderforward

import (
	"cmp"
	"context"
	"crypto/tls"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
)

// Stable wire values.
const (
	// HeaderForwarded marks a request relayed by a follower. Its value is
	// always "1"; any non-empty value on an incoming request counts.
	HeaderForwarded = "X-CodeQ-Forwarded"

	// DefaultTimeout bounds one forwarded request (C1.5).
	DefaultTimeout = 10 * time.Second

	// DialTimeout bounds the connect to the leader, and its TLS handshake.
	DialTimeout = 5 * time.Second

	// MaxBodyBytes is the largest body a follower buffers for forwarding. The
	// configured limits.maxBodyBytes is applied before, on every node, and
	// the configuration keeps it at or below this value in Raft mode
	// (config.MaxRaftBodyBytes), so this bound is a second line.
	MaxBodyBytes int64 = 16 << 20

	// maxClaimWaitSeconds mirrors the scheduler's long-poll cap.
	maxClaimWaitSeconds = 30

	idleConnTimeout = 90 * time.Second
)

// Leadership reports whether this node may write to one Raft group. It is
// satisfied by *pebble.DB: nil when this node leads the group (or the store
// is standalone), otherwise an error that implements domain.LeaderHint with
// the leader's configured HTTP URL.
type Leadership interface {
	RequireWriteLeader() error
	// RequireCurrentLeader also waits, right after an election, until this
	// node's store holds what the previous leaders of the group committed.
	RequireCurrentLeader(ctx context.Context) error
	// The group confirms that this node still leads it, before an answer
	// that needed no commit leaves the node.
	leadership.Group
}

// Config builds a Forwarder.
type Config struct {
	// Peers returns the base URL of every node of the cluster by its ID. Only
	// these are forward targets. It is asked for every request, because nodes
	// can join and leave while this one runs.
	Peers func() map[string]string
	// SelfID is this node's Raft ID; its own URL is never a target.
	SelfID string
	// Groups lists every Raft group this process serves, in shard order.
	Groups []Leadership
	// Logger receives one bounded, secret-free line per failed forward.
	Logger *slog.Logger
	// DialTLS opens the connections to the peers with an https:// address.
	// Without it they have to present a certificate that the system trusts,
	// and this node presents none.
	DialTLS func(ctx context.Context, network, addr string) (net.Conn, error)
	// ClaimsUntil ends when this node stops waiting for the answers to the claims that
	// it has passed on. They get none then, and their callers no task. Without it they
	// wait as long as their callers want.
	ClaimsUntil context.Context
	// Timeout overrides DefaultTimeout (tests only).
	Timeout time.Duration
	// LeaderWait overrides DefaultLeaderWait (tests only).
	LeaderWait time.Duration
	// Transport overrides the HTTP transport (tests only).
	Transport http.RoundTripper
}

// Forwarder relays requests to the Raft leader. A nil *Forwarder is valid:
// its middleware passes requests through and a not-leader error becomes 503.
type Forwarder struct {
	peers  func() map[string]string
	selfID string
	groups []Leadership
	// confirmable is groups, as the requests this node serves see them.
	confirmable []leadership.Group
	logger      *slog.Logger
	timeout     time.Duration
	client      *http.Client
	// leaderWait is how long a request waits for a leader.
	leaderWait time.Duration
	// claimsUntil is Config.ClaimsUntil, and never ends without one.
	claimsUntil context.Context
	// here is the HTTP API of this node, or nil (ServeHere).
	here http.Handler
}

// New returns a Forwarder. Peer values that are not absolute http(s) base URLs
// are never a target; the ones that are there now are logged.
func New(cfg Config) *Forwarder {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	transport := cfg.Transport
	if transport == nil {
		transport = newTransport(cfg.DialTLS)
	}
	peers := cfg.Peers
	if peers == nil {
		peers = func() map[string]string { return nil }
	}
	claimsUntil := cfg.ClaimsUntil
	if claimsUntil == nil {
		claimsUntil = context.Background()
	}
	f := &Forwarder{
		peers:       peers,
		selfID:      cfg.SelfID,
		groups:      append([]Leadership(nil), cfg.Groups...),
		logger:      logger,
		timeout:     timeout,
		leaderWait:  cmp.Or(cfg.LeaderWait, DefaultLeaderWait),
		claimsUntil: claimsUntil,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	for _, g := range f.groups {
		f.confirmable = append(f.confirmable, g)
	}
	for id, addr := range peers() {
		if !validPeerURL(addr) {
			logger.Warn("raft peer HTTP address excluded from leader forwarding", "event", "codeq_leader_forward_config", "peer", id)
		}
	}
	return f
}

// newTransport never uses an environment proxy, so the bearer token only
// travels to the configured peer.
//
// It keeps every connection for the next request, as many as there were requests at
// once, until nobody has needed it for idleConnTimeout. A connection that is closed after
// one request keeps its port for up to a minute, so a busy node would run out of ports.
func newTransport(dialTLS func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	dialer := &net.Dialer{Timeout: DialTimeout, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		DialTLSContext:        dialTLS,
		MaxIdleConnsPerHost:   math.MaxInt,
		IdleConnTimeout:       idleConnTimeout,
		TLSHandshakeTimeout:   DialTimeout,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
}

func validPeerURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// Groups returns the Raft groups of this node, for whoever answers writes
// that do not come over HTTP. It is empty on a node without Raft.
func (f *Forwarder) Groups() []leadership.Group {
	if f == nil {
		return nil
	}
	return f.confirmable
}

// allowedTarget reports whether addr is exactly the URL of another node, and
// not this node's own.
func (f *Forwarder) allowedTarget(addr string) bool {
	if !validPeerURL(addr) {
		return false
	}
	peers := f.peers()
	if addr == peers[f.selfID] {
		return false
	}
	for _, peer := range peers {
		if peer == addr {
			return true
		}
	}
	return false
}

// knowsOthers reports whether this node has the address of another one, and so a node that
// it can pass a request on to.
func (f *Forwarder) knowsOthers() bool {
	peers := f.peers()
	for _, peer := range peers {
		if peer != peers[f.selfID] && validPeerURL(peer) {
			return true
		}
	}
	return false
}

// targetURL joins the peer base URL with the original escaped path and
// query, exactly as the former 307 Location did.
func targetURL(peer string, original *url.URL) string {
	return strings.TrimSuffix(peer, "/") + original.RequestURI()
}
