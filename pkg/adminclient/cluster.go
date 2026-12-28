package adminclient

import (
	"context"
	"net/http"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

const (
	clusterPath = "/v1/codeq/admin/cluster"
	membersPath = clusterPath + "/members"
	memberPath  = membersPath + "/{id}"

	// changeTime is how long the server may work on one change of the cluster before it
	// answers. It gives up after 30 seconds, and may have waited for a leader before.
	changeTime = 75 * time.Second
	// joinTime is how long AddMember waits when the context does not say.
	joinTime = 2 * time.Minute
	// joinStep is how long the server waits for a new member in one request. Many
	// proxies end a request that takes a minute.
	joinStep = 30 * time.Second
)

// Member is a node of a cluster.
type Member struct {
	// ID is the raft.selfId of the node.
	ID string `json:"id"`
	// RaftAddr is where the other nodes reach it, as host:port.
	RaftAddr string `json:"raftAddr"`
	// HTTPAddr is the base URL of its HTTP API.
	HTTPAddr string `json:"httpAddr"`
}

// Cluster is who belongs to a cluster.
type Cluster struct {
	ID     string  `json:"clusterId,omitempty"`
	Shards []Shard `json:"groups"`
	// Leftover are the nodes of a change that did not finish. Repeating it, or
	// removing them, does.
	Leftover []Member `json:"leftover,omitempty"`
	// Recovery is there when the node that answered will go on without lost members.
	Recovery *Recovery `json:"recovery,omitempty"`
	// Awaited are the members that this node waits for since it did.
	Awaited []string `json:"awaited,omitempty"`
}

// Shard is one shard of a cluster and its members.
type Shard struct {
	Number int `json:"group"`
	// Leader is empty while the shard has none.
	Leader  string        `json:"leader"`
	Members []ShardMember `json:"members"`
}

// ShardMember is a member of one shard.
type ShardMember struct {
	ID       string `json:"id"`
	RaftAddr string `json:"raftAddr"`
	HTTPAddr string `json:"httpAddr"`
	// Suffrage is voter or non-voter.
	Suffrage string `json:"suffrage"`
	Leader   bool   `json:"leader"`
	// LastContactMs is how long ago the member answered the leader, and nil when
	// nobody knows.
	LastContactMs *int64 `json:"lastContactMs,omitempty"`
	// AppliedIndex is the last log entry the member holds. When it did not say,
	// AppliedIndex is nil and Problem says why.
	AppliedIndex *uint64 `json:"appliedIndex,omitempty"`
	Problem      string  `json:"problem,omitempty"`
}

// MemberChange is what a change of the members came to.
type MemberChange struct {
	// ID is the member that joined, that left, or that leads now.
	ID     string `json:"id"`
	Shards int    `json:"groups"`
	// Changed is false when the cluster was that way before. That can be the work of
	// this same call, when it had to send its request again.
	Changed bool `json:"changed"`
	// Recovery is there when the change waits for the restart of a node.
	Recovery *Recovery `json:"recovery,omitempty"`
}

// Recovery is how a cluster goes on that has lost its quorum for good.
type Recovery struct {
	// Restart is the node to restart. It goes on without the ones in Lost then, with
	// the ones in Stay.
	Restart string   `json:"restart"`
	Lost    []string `json:"lost"`
	Stay    []string `json:"stay"`
}

// RaftStatus is what one node knows about the leaders of the shards.
type RaftStatus struct {
	// Enabled is false on a server without Raft, which has no Shards here.
	Enabled bool          `json:"enabled"`
	Shards  []ShardStatus `json:"groups,omitempty"`
}

// ShardStatus is what one node knows about the leader of a shard.
type ShardStatus struct {
	Number   int  `json:"shardIdx"`
	IsLeader bool `json:"isLeader"`
	// Standing is what the node is in the shard: voter, non-voter, removed or
	// not-added.
	Standing string `json:"standing"`
	SelfID   string `json:"selfId"`
	SelfAddr string `json:"selfAddr"`
	// LeaderID, LeaderAddr and LeaderHTTPAddr are empty while HasLeader is false. The
	// last one also is while this node does not know it.
	LeaderID       string `json:"leaderId"`
	LeaderAddr     string `json:"leaderAddr"`
	LeaderHTTPAddr string `json:"leaderHTTPAddr,omitempty"`
	HasLeader      bool   `json:"hasLeader"`
}

// GetCluster returns who belongs to the cluster, shard by shard.
func (c *Client) GetCluster(ctx context.Context) (*Cluster, error) {
	return fetch[Cluster](ctx, c, request(http.MethodGet, membersPath))
}

// AddMember makes a node a member and returns once it votes in every shard. The node has
// to run already, as docs/cluster-operations.md of the server says. AddMember waits for it
// until the context ends, and for two minutes when that has no deadline. A call that ended
// before can be repeated and goes on from there.
func (c *Client) AddMember(ctx context.Context, m Member) (*MemberChange, error) {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		deadline = time.Now().Add(joinTime)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	// The server says what the new member lacks when it stops waiting. That has to be
	// before the context ends.
	step := max(time.Second, min(time.Until(deadline)-time.Second, joinStep).Truncate(time.Second))
	r := request(http.MethodPost, membersPath).where("timeoutSeconds", number(int(step/time.Second))).with(m)
	return fetch[MemberChange](ctx, c, r.change())
}

// change returns the request as one that changes who belongs to the cluster or who leads
// it. It waits for a member that is not ready for that.
func (r call) change() call {
	r.Wait, r.waits = changeTime, passes
	return r
}

// passes reports whether a refusal ends by itself, as that of a node that is not ready.
func passes(refusal error) bool {
	verdict, _ := remote.Judge(refusal)
	return verdict == remote.Later
}

// RemoveMember takes a node out of the cluster, whether it runs or not. It is refused
// with domain.ErrQuorumAtRisk when too few members would be left that can confirm a
// write. A node that is no member is no error.
//
// While a member is not ready for the change, RemoveMember waits until the context ends.
func (c *Client) RemoveMember(ctx context.Context, id string) (*MemberChange, error) {
	return fetch[MemberChange](ctx, c, request(http.MethodDelete, memberPath, id).change())
}

// ForceRemoveMember takes a node out although the next failure stops the cluster then.
//
// It is also how a cluster goes on that has lost its quorum for good. What only the
// lost nodes had is gone then, so follow docs/cluster-operations.md of the server. All
// lost nodes have to be given up at the same node, and the answer comes from that one.
// The call therefore returns an AddressError when HTTPBaseURL has several addresses. It
// cannot see a load balancer behind a single one: give it the address of the node itself.
func (c *Client) ForceRemoveMember(ctx context.Context, id string) (*MemberChange, error) {
	r := request(http.MethodDelete, memberPath, id).where("force", "true").change()
	if c.api.Nodes().Len() > 1 {
		r.err = &remote.AddressError{Reason: "a forced removal has to go to one node: give the address of that node alone"}
	}
	return fetch[MemberChange](ctx, c, r)
}

// TransferLeadership hands the leadership of every shard to one member. An empty to
// leaves the choice to the server.
//
// The server can choose another member each time, so the client does not send such a
// request again when its outcome is unknown. While a member is not ready for the change,
// TransferLeadership waits until the context ends.
func (c *Client) TransferLeadership(ctx context.Context, to string) (*MemberChange, error) {
	r := request(http.MethodPost, clusterPath+"/transfer").with(struct {
		To string `json:"to,omitempty"`
	}{to}).change()
	r.once = to == ""
	return fetch[MemberChange](ctx, c, r)
}

// RaftStatus returns what the node that answers knows about the leaders of the
// shards. Any token may ask.
func (c *Client) RaftStatus(ctx context.Context) (*RaftStatus, error) {
	return fetch[RaftStatus](ctx, c, request(http.MethodGet, "/v1/codeq/raft/status"))
}
