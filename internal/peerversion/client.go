// Package peerversion asks the other nodes of a Raft cluster which cluster
// versions they support (ADR 0024), where they take gRPC streams, and whether
// they are ready. A node answers on GET /version and GET /readyz, at its HTTP
// address.
package peerversion

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

const (
	// maxBody is far above the size of the answer. A peer address that points
	// to something else must not make this node read without end.
	maxBody = 64 << 10

	// DialTimeout bounds the connect to a peer, and its TLS handshake.
	DialTimeout = 2 * time.Second
)

// Client asks peers for their report. It is safe for concurrent use.
type Client struct {
	address func(node string) string
	http    *http.Client
}

// New returns a client. address returns the HTTP base URL of a node by its ID,
// or "" when nobody has given one. dialTLS opens the connections to the
// https:// ones; without it they have to present a certificate that the system
// trusts, and this node presents none.
func New(address func(node string) string, dialTLS func(ctx context.Context, network, addr string) (net.Conn, error)) *Client {
	dialer := &net.Dialer{Timeout: DialTimeout, KeepAlive: 30 * time.Second}
	return &Client{address: address, http: &http.Client{
		Transport: &http.Transport{
			// Peers are reached directly, as leader forwarding does.
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			DialTLSContext:      dialTLS,
			MaxIdleConnsPerHost: 1,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: DialTimeout,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Streams are the addresses at which a node takes the gRPC streams of its clients.
// The field of a listener that is off is empty.
//
// On GET /version an address is host:port when the settings of the node name one for
// its clients. Otherwise it is :port, because a node does not know at which of its
// names or addresses the others reach it.
type Streams struct {
	Worker   string `json:"workerStreamAddr,omitempty"`
	Producer string `json:"producerStreamAddr,omitempty"`
}

// at returns the addresses with a host in each: where a node has named none, the one
// at which it answers over HTTP. What is no address is left out.
func (s Streams) at(httpAddr string) Streams {
	var host string
	if u, err := url.Parse(httpAddr); err == nil {
		host = u.Hostname()
	}
	full := func(addr string) string {
		own, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" || own == "" && host == "" {
			return ""
		}
		return net.JoinHostPort(cmp.Or(own, host), port)
	}
	return Streams{Worker: full(s.Worker), Producer: full(s.Producer)}
}

// answer is what this package reads of GET /version.
type answer struct {
	clusterversion.Report
	Streams
}

// Report asks one member.
func (c *Client) Report(ctx context.Context, node string) (clusterversion.Report, error) {
	got, err := c.ask(ctx, node)
	return got.Report, err
}

// Streams asks one member where it takes streams. Each address it returns has a host
// and a port. A release before v0.9.0 does not say: that is the zero Streams, not an
// error.
func (c *Client) Streams(ctx context.Context, node string) (Streams, error) {
	got, err := c.ask(ctx, node)
	return got.at(c.address(node)), err
}

// At asks whichever node answers at an HTTP base URL. A release that serves no
// /version, or one whose answer has no cluster versions, supports version 0
// and nothing above it: that is the zero Report, not an error.
func (c *Client) At(ctx context.Context, addr string) (clusterversion.Report, error) {
	got, err := c.get(ctx, versionURL(addr))
	return got.Report, err
}

func versionURL(addr string) string { return strings.TrimSuffix(addr, "/") + "/version" }

func (c *Client) ask(ctx context.Context, node string) (answer, error) {
	addr := c.address(node)
	if addr == "" {
		return answer{}, &NoAddressError{Node: node}
	}
	target := versionURL(addr)
	got, err := c.get(ctx, target)
	if err != nil {
		return answer{}, err
	}
	if got.NodeID != "" && got.NodeID != node {
		return answer{}, &WrongNodeError{URL: target, Asked: node, Answered: got.NodeID}
	}
	return got, nil
}

func (c *Client) get(ctx context.Context, target string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return answer{}, fmt.Errorf("ask for its version: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return answer{}, fmt.Errorf("ask for its version: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	switch {
	case err != nil:
		return answer{}, fmt.Errorf("read its version: %w", err)
	case resp.StatusCode == http.StatusNotFound:
		return answer{}, nil
	case resp.StatusCode != http.StatusOK:
		return answer{}, &StatusError{URL: target, Status: resp.StatusCode}
	}
	var got answer
	if err := json.Unmarshal(body, &got); err != nil {
		return answer{}, fmt.Errorf("read its version from %s: %w", target, err)
	}
	return got, nil
}

// Ready asks a member whether it takes requests now, and returns why not. It does not
// while it shuts down, has no store or misses the leader of a shard, and it does not
// answer when it is gone. v0.7.0 has the route too.
func (c *Client) Ready(ctx context.Context, node string) error {
	addr := c.address(node)
	if addr == "" {
		return &NoAddressError{Node: node}
	}
	url := strings.TrimSuffix(addr, "/") + "/readyz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("ask whether it is ready: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("ask whether it is ready: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Read to the end, the connection serves the next question too.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode != http.StatusOK {
		return &StatusError{URL: url, Status: resp.StatusCode}
	}
	return nil
}

// NoAddressError reports a member that has no record and that
// raft.peerHTTPAddrs does not name. Nobody can tell which build it runs.
type NoAddressError struct {
	Node string
}

func (e *NoAddressError) Error() string {
	return "raft.peerHTTPAddrs has no address for " + e.Node
}

// StatusError reports an answer that is neither a version nor the 404 of a
// release that serves none.
type StatusError struct {
	URL    string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s answered %d %s", e.URL, e.Status, http.StatusText(e.Status))
}

// WrongNodeError reports an address that leads to another node than the one it
// is given for, such as a load balancer in front of the cluster. Its answer
// says nothing about the node that was asked.
type WrongNodeError struct {
	URL      string
	Asked    string
	Answered string
}

func (e *WrongNodeError) Error() string {
	return fmt.Sprintf("%s, the address given for %s, was answered by %s", e.URL, e.Asked, e.Answered)
}
