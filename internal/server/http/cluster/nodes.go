package cluster

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Where the server has the routes that a node asks another one on.
const (
	membersPath     = "/v1/codeq/admin/cluster/members"
	nodePath        = "/v1/codeq/admin/cluster/node"
	welcomePath     = nodePath + "/welcome"
	groupsPath      = nodePath + "/groups"
	transferredPath = nodePath + "/transferred"
)

const (
	// questionTimeout bounds what a node answers from memory, or with one write.
	questionTimeout = 5 * time.Second
	// stepTimeout bounds one step in a group: an entry that a quorum confirms,
	// or a leadership that arrives.
	stepTimeout = 15 * time.Second
)

// Nodes asks other nodes for what their Handler answers. It is the
// membersapp.Nodes of the server.
type Nodes struct {
	// Call sends a request to the node at an address: leaderforward.Call.
	Call func(ctx context.Context, method, addr, path string, in, out any) error
	// Report asks the node at an address for its version.
	Report func(ctx context.Context, addr string) (clusterversion.Report, error)
}

var _ membersapp.Nodes = Nodes{}

// Version asks a node who it is.
func (n Nodes) Version(ctx context.Context, addr string) (clusterversion.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, questionTimeout)
	defer cancel()
	return n.Report(ctx, addr)
}

// View asks a node for its part in every group.
func (n Nodes) View(ctx context.Context, addr string) (node membership.Node, err error) {
	err = n.call(ctx, questionTimeout, http.MethodGet, addr, nodePath, nil, &node)
	return node, err
}

// Welcome tells a node what it has to hold before it is a member.
func (n Nodes) Welcome(ctx context.Context, addr string, w membership.Welcome) (node membership.Node, err error) {
	err = n.call(ctx, questionTimeout, http.MethodPost, addr, welcomePath, w, &node)
	return node, err
}

// Take has a node do one step in a group that it leads.
func (n Nodes) Take(ctx context.Context, addr string, group int, step membership.Step) (after membership.Group, err error) {
	err = n.call(ctx, stepTimeout, http.MethodPost, addr, groupsPath+"/"+strconv.Itoa(group), step, &after)
	return after, err
}

// Remove has a node remove another one.
func (n Nodes) Remove(ctx context.Context, addr, id string, force bool) (outcome membership.Outcome, err error) {
	path := membersPath + "/" + url.PathEscape(id) + "?" + forceQuery + "=" + strconv.FormatBool(force)
	err = n.call(ctx, membersapp.ChangeTimeout, http.MethodDelete, addr, path, nil, &outcome)
	return outcome, err
}

// Transferred has the node that leads every group now keep the audit record of the
// transfer.
func (n Nodes) Transferred(ctx context.Context, addr string, t membership.Transferred) error {
	var kept membership.Outcome
	return n.call(ctx, questionTimeout, http.MethodPost, addr, transferredPath, t, &kept)
}

func (n Nodes) call(ctx context.Context, timeout time.Duration, method, addr, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := n.Call(ctx, method, addr, path, in, out)
	switch domain.CodeOf(err) {
	case domain.ErrInvalidRequest.Code, domain.ErrNotFound.Code:
		// This node has written the request, and has checked what an operator put
		// into it, so nobody but the other release finds a fault with it.
		return &OtherReleaseError{Addr: addr, Cause: err}
	default:
		return err
	}
}

// OtherReleaseError reports a node that does not understand what this one asks of
// it.
type OtherReleaseError struct {
	Addr  string
	Cause error
}

func (e *OtherReleaseError) Error() string {
	return fmt.Sprintf("%s runs another release, which does not understand this one (%v): finish the upgrade and repeat the request", e.Addr, e.Cause)
}

// Unwrap gives the error the code domain.ErrFeatureUnavailable: to wait does not
// help.
func (e *OtherReleaseError) Unwrap() error {
	return domain.ErrFeatureUnavailable.Withf("%s", e.Error())
}
