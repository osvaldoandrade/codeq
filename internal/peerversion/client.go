// Package peerversion asks the other nodes of a Raft cluster which cluster
// versions they support (ADR 0024). A node answers on GET /version, at the
// HTTP address raft.peerHTTPAddrs gives for it.
package peerversion

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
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
	addrs map[string]string
	http  *http.Client
}

// New returns a client for the peers in addrs, a map of node ID to HTTP base
// URL. dialTLS opens the connections to the https:// ones; without it they
// have to present a certificate that the system trusts, and this node presents
// none.
func New(addrs map[string]string, dialTLS func(ctx context.Context, network, addr string) (net.Conn, error)) *Client {
	dialer := &net.Dialer{Timeout: DialTimeout, KeepAlive: 30 * time.Second}
	return &Client{addrs: addrs, http: &http.Client{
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

// Report asks one node. A release that serves no /version, or one whose
// answer has no cluster versions, supports version 0 and nothing above it:
// that is the zero Report, not an error.
func (c *Client) Report(ctx context.Context, node string) (clusterversion.Report, error) {
	addr := c.addrs[node]
	if addr == "" {
		return clusterversion.Report{}, &NoAddressError{Node: node}
	}
	url := strings.TrimSuffix(addr, "/") + "/version"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return clusterversion.Report{}, fmt.Errorf("ask for its version: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return clusterversion.Report{}, fmt.Errorf("ask for its version: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	switch {
	case err != nil:
		return clusterversion.Report{}, fmt.Errorf("read its version: %w", err)
	case resp.StatusCode == http.StatusNotFound:
		return clusterversion.Report{}, nil
	case resp.StatusCode != http.StatusOK:
		return clusterversion.Report{}, &StatusError{URL: url, Status: resp.StatusCode}
	}
	var report clusterversion.Report
	if err := json.Unmarshal(body, &report); err != nil {
		return clusterversion.Report{}, fmt.Errorf("read its version from %s: %w", url, err)
	}
	if report.NodeID != "" && report.NodeID != node {
		return clusterversion.Report{}, &WrongNodeError{URL: url, Asked: node, Answered: report.NodeID}
	}
	return report, nil
}

// NoAddressError reports a member raft.peerHTTPAddrs does not name. Nobody
// can tell which build it runs.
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

// WrongNodeError reports an address that leads to another node than the one
// raft.peerHTTPAddrs gives it for, such as a load balancer in front of the
// cluster. Its answer says nothing about the node that was asked.
type WrongNodeError struct {
	URL      string
	Asked    string
	Answered string
}

func (e *WrongNodeError) Error() string {
	return fmt.Sprintf("%s, the address raft.peerHTTPAddrs gives for %s, was answered by %s", e.URL, e.Asked, e.Answered)
}
