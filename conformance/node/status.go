package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
)

// Status is what a node says about the Raft groups it has a part in. It is its own view, and
// another node can have another one.
type Status struct {
	Enabled   bool       `json:"enabled"`
	NumGroups int        `json:"numGroups"`
	Groups    []Standing `json:"groups"`
}

// Standing is what a node says about itself and the leader of one group.
type Standing struct {
	ShardIdx       int    `json:"shardIdx"`
	IsLeader       bool   `json:"isLeader"`
	Standing       string `json:"standing"`
	SelfID         string `json:"selfId"`
	SelfAddr       string `json:"selfAddr"`
	LeaderID       string `json:"leaderId"`
	LeaderAddr     string `json:"leaderAddr"`
	LeaderHTTPAddr string `json:"leaderHTTPAddr"`
	HasLeader      bool   `json:"hasLeader"`
}

// Report is what a node says about its cluster.
type Report struct {
	GoVersion  string   `json:"goVersion"`
	DataFormat int      `json:"dataFormatVersion"`
	Formed     bool     `json:"formed"`
	ClusterID  string   `json:"clusterId"`
	NodeID     string   `json:"nodeId"`
	Empty      *bool    `json:"empty"`
	Losses     []string `json:"losses"`
	Stayed     []string `json:"stayed"`
}

// Status asks the node for its view of the groups. A node that does not answer has none.
func (n *Node) Status() (status Status) {
	_ = n.look("/v1/codeq/raft/status", &status)
	return status
}

// Report asks the node for its cluster. A node that does not answer reports nothing.
func (n *Node) Report() (report Report) {
	_ = n.look("/version", &report)
	return report
}

// InGo reports whether the server is the one in Go. ADR 0032 says what is different in the one
// in Rust, and a test asks for nothing else.
func (n *Node) InGo() bool {
	n.tb.Helper()
	version := n.Report().GoVersion
	if version == "" {
		n.tb.Fatal("the server does not say what it was built with")
	}
	return strings.HasPrefix(version, "go")
}

// Ready reports whether the node says that it is ready.
func (n *Node) Ready() bool { return n.look("/readyz", nil) == nil }

// Group is one Raft group as a node sees it. Each question asks the node again.
type Group struct {
	node  *Node
	index int
}

// Groups returns the Raft groups of the node, one for each shard.
func (n *Node) Groups() []*Group {
	groups := make([]*Group, n.Status().NumGroups)
	for i := range groups {
		groups[i] = &Group{node: n, index: i}
	}
	return groups
}

// Now returns what the node says about the group. A node that does not answer says nothing.
func (g *Group) Now() Standing {
	if groups := g.node.Status().Groups; g.index < len(groups) {
		return groups[g.index]
	}
	return Standing{}
}

// IsLeader reports whether the node leads the group.
func (g *Group) IsLeader() bool { return g.Now().IsLeader }

// LeaderInfo returns the leader that the node knows, with the address of its Raft port.
func (g *Group) LeaderInfo() (id, address string) {
	now := g.Now()
	return now.LeaderID, now.LeaderAddr
}

// LeaderHTTPAddr returns where the node sends what only the leader can do.
func (g *Group) LeaderHTTPAddr() string { return g.Now().LeaderHTTPAddr }

// Metrics reads the series of some metrics.
func (n *Node) Metrics(names ...string) metric.Samples {
	n.tb.Helper()
	from := n.direct()
	if n.Client != nil {
		from = n.URL()
	}
	return metric.Scrape(n.tb, from, names...)
}

// direct is the address of the server itself, for what no client of the test asks.
func (n *Node) direct() string { return n.scheme() + "://" + n.Address }

func (n *Node) scheme() string {
	if n.Client != nil {
		return "https"
	}
	return "http"
}

func (n *Node) client() *http.Client {
	if n.Client != nil {
		return n.Client
	}
	return http.DefaultClient
}

func (n *Node) look(path string, v any) error {
	ctx, cancel := context.WithTimeout(context.Background(), lookTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.direct()+path, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+n.Token)
	answer, err := n.client().Do(req)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	body, err := io.ReadAll(answer.Body)
	if err != nil || v == nil && answer.StatusCode == http.StatusOK {
		return err
	}
	if answer.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %d %s", path, answer.StatusCode, body)
	}
	return json.Unmarshal(body, v)
}
