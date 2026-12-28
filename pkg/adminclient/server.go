package adminclient

import (
	"context"
	"net/http"
)

// ServerVersion is the build of a node and the cluster version it is at.
type ServerVersion struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuiltAt   string `json:"builtAt"`
	GoVersion string `json:"goVersion"`
	// MinClusterVersion and MaxClusterVersion are what the build can run at, and
	// ClusterVersion is what it runs at.
	MinClusterVersion int `json:"minClusterVersion"`
	MaxClusterVersion int `json:"maxClusterVersion"`
	ClusterVersion    int `json:"clusterVersion"`
	// PinnedClusterVersion is raft.maxClusterVersion, when the node sets it.
	PinnedClusterVersion *int   `json:"pinnedClusterVersion,omitempty"`
	ClusterID            string `json:"clusterId,omitempty"`
	// NodeID is the raft.selfId of the node.
	NodeID string `json:"nodeId,omitempty"`
	// Empty is true while the node holds nothing of its cluster: it is there for the
	// first time, or it has lost its data directory. Without Raft it is nil.
	Empty *bool `json:"empty,omitempty"`
	// Losses are the nodes that the cluster has gone on without, each time that it had
	// lost its quorum for good, and Stayed those that it went on with the last time.
	Losses []string `json:"losses,omitempty"`
	Stayed []string `json:"stayed,omitempty"`
	// WorkerStreamAddr and ProducerStreamAddr are where the node takes the gRPC streams,
	// and empty when it takes none. ":<port>" is a port at the host of the node.
	WorkerStreamAddr   string `json:"workerStreamAddr,omitempty"`
	ProducerStreamAddr string `json:"producerStreamAddr,omitempty"`
}

// Version returns which build the node that answers runs.
func (c *Client) Version(ctx context.Context) (*ServerVersion, error) {
	return fetch[ServerVersion](ctx, c, request(http.MethodGet, "/version"))
}
