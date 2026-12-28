// Package cluster exposes the members of a Raft cluster over HTTP (ADR 0023):
// four routes for an operator, which the leader of the first shard group
// answers, and four about one node, which that node answers itself. The leader
// asks them of the others when it carries out what the operator wants.
//
// Those four are the protocol between the nodes of a cluster. They can change in
// any release, and two releases meet on them during an upgrade. A node refuses a
// request that has a field it does not know, or that lacks one it needs, before it
// does anything, and Nodes says so to the operator. A new field therefore waits
// for the cluster version at which every node knows it. An answer may have new
// fields at any time.
package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The parameters of the routes.
const (
	IDParam    = "id"
	GroupParam = "group"

	forceQuery   = "force"
	timeoutQuery = "timeoutSeconds"

	// maxAddTimeout is how many seconds an add may ask for. A new member can
	// have a large state to copy.
	maxAddTimeout = 3600
)

// Service is the transport-owned use-case boundary. The context of a call names
// the caller for the requests to other nodes: leaderforward.WithCaller.
type Service interface {
	// Available returns an error while the cluster cannot do what the routes of
	// an operator ask for.
	Available() error
	Members(ctx context.Context) (membership.Overview, error)
	Add(ctx context.Context, m membership.Member, by string, within time.Duration) (membership.Outcome, error)
	Remove(ctx context.Context, id, by string, force bool) (membership.Outcome, error)
	// RemoveLost is Remove once the quorum is lost. planned is false while it is
	// not, and then nothing has happened.
	RemoveLost(ctx context.Context, id, by string) (outcome membership.Outcome, planned bool, err error)
	Transfer(ctx context.Context, to, by string) (membership.Outcome, error)

	View(ctx context.Context) (membership.Node, error)
	Welcome(ctx context.Context, w membership.Welcome) (membership.Node, error)
	Take(ctx context.Context, group int, step membership.Step) (membership.Group, error)
	Transferred(ctx context.Context, t membership.Transferred) (membership.Outcome, error)
}

var errNoCluster = domain.ErrFeatureUnavailable.Withf("this node runs without raft.enabled and has no other members")

// Handler translates the use cases to HTTP.
type Handler struct {
	service Service
}

// NewHandler builds the handler. service is nil on a node without Raft.
func NewHandler(service Service) *Handler { return &Handler{service: service} }

// Clustered returns an error on a node without Raft, which has nothing to say
// on any of the routes.
func (h *Handler) Clustered() error {
	if h.service == nil {
		return errNoCluster
	}
	return nil
}

// Available returns an error while the routes of an operator cannot do what they
// are there for.
func (h *Handler) Available() error {
	if err := h.Clustered(); err != nil {
		return err
	}
	return h.service.Available()
}

// Members lists the members of every shard group.
func (h *Handler) Members(c *gin.Context) {
	overview, err := h.service.Members(leaderforward.WithCaller(c))
	answer(c, overview, err)
}

// Add makes a node a member and waits until it is one.
func (h *Handler) Add(c *gin.Context) {
	within, err := addTimeout(c)
	if err != nil {
		apierror.Write(c, err)
		return
	}
	var m membership.Member
	if err := decode(c, &m); err != nil {
		apierror.Write(c, apierror.Body(err))
		return
	}
	outcome, err := h.service.Add(leaderforward.WithCaller(c), m, middleware.Subject(c), within)
	answer(c, outcome, err)
}

// Remove takes a node out of the cluster. It succeeds for one that is no
// member, so it can be repeated.
func (h *Handler) Remove(c *gin.Context) {
	force, err := wantsForce(c)
	if err != nil {
		apierror.Write(c, err)
		return
	}
	outcome, err := h.service.Remove(leaderforward.WithCaller(c), c.Param(IDParam), middleware.Subject(c), force)
	answer(c, outcome, err)
}

// RemoveLost answers a forced removal when the quorum of the cluster is lost.
// Remove needs a leader and there is none, so the node that was asked is told to
// go on without the member. It does when it starts the next time, and until then
// the answer is 202. Remove answers every other request.
func (h *Handler) RemoveLost(c *gin.Context) {
	if force, err := wantsForce(c); err != nil || !force || h.service == nil {
		return
	}
	outcome, planned, err := h.service.RemoveLost(leaderforward.WithCaller(c), c.Param(IDParam), middleware.Subject(c))
	switch {
	case err != nil:
		apierror.Write(c, err)
	case planned && outcome.Recovery != nil:
		c.AbortWithStatusJSON(http.StatusAccepted, outcome)
	case planned:
		c.AbortWithStatusJSON(http.StatusOK, outcome)
	}
}

// Transfer hands the leadership of every group to one member. The body can name
// it, and can be left out.
func (h *Handler) Transfer(c *gin.Context) {
	var req struct {
		To string `json:"to"`
	}
	if err := decode(c, &req); err != nil && !errors.Is(err, io.EOF) {
		apierror.Write(c, apierror.Body(err))
		return
	}
	outcome, err := h.service.Transfer(leaderforward.WithCaller(c), req.To, middleware.Subject(c))
	answer(c, outcome, err)
}

// AddTimeout returns how long the leader may work on an Add, for the follower
// that forwards the request. The leader refuses a request that says it wrong.
func AddTimeout(c *gin.Context) time.Duration {
	within, err := addTimeout(c)
	if err != nil {
		return 0
	}
	return within
}

// ChangeTimeout returns the same for a removal and a transfer.
func ChangeTimeout(*gin.Context) time.Duration { return membersapp.ChangeTimeout }

func addTimeout(c *gin.Context) (time.Duration, error) {
	value, given := c.GetQuery(timeoutQuery)
	if !given {
		return membersapp.DefaultAddTimeout, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds < 1 || seconds > maxAddTimeout {
		return 0, &membership.InvalidMemberError{Field: timeoutQuery, Problem: fmt.Sprintf("must be a number from 1 to %d", maxAddTimeout)}
	}
	return time.Duration(seconds) * time.Second, nil
}

// wantsForce refuses anything but true and false, so nobody takes a removal for
// a forced one or the other way round.
func wantsForce(c *gin.Context) (bool, error) {
	switch value, given := c.GetQuery(forceQuery); {
	case !given || value == "false":
		return false, nil
	case value == "true":
		return true, nil
	default:
		return false, &membership.InvalidMemberError{Field: forceQuery, Problem: "must be true or false"}
	}
}

// View reports the part of this node in every group.
func (h *Handler) View(c *gin.Context) {
	node, err := h.service.View(leaderforward.WithCaller(c))
	answerItself(c, node, err)
}

// Welcome tells this node what it has to hold before it is a member.
func (h *Handler) Welcome(c *gin.Context) {
	var w membership.Welcome
	if err := decode(c, &w); err != nil {
		apierror.Write(c, apierror.Body(err))
		return
	}
	node, err := h.service.Welcome(leaderforward.WithCaller(c), w)
	answerItself(c, node, err)
}

// Take does one step in a group that this node leads.
func (h *Handler) Take(c *gin.Context) {
	number, err := strconv.Atoi(c.Param(GroupParam))
	if err != nil {
		apierror.Write(c, domain.ErrNotFound.Withf("there is no group %q", c.Param(GroupParam)))
		return
	}
	var step membership.Step
	if err := decode(c, &step); err != nil {
		apierror.Write(c, apierror.Body(err))
		return
	}
	group, err := h.service.Take(leaderforward.WithCaller(c), number, step)
	answerItself(c, group, err)
}

// Transferred keeps the audit record of a transfer to this node.
func (h *Handler) Transferred(c *gin.Context) {
	var t membership.Transferred
	if err := decode(c, &t); err != nil {
		apierror.Write(c, apierror.Body(err))
		return
	}
	outcome, err := h.service.Transferred(leaderforward.WithCaller(c), t)
	answerItself(c, outcome, err)
}

// decode reads the one JSON object of a body. An empty body is io.EOF. A field
// that this build does not know is an error: a person has mistyped it, or a node of
// a later release means more by the request than this one would do.
func decode(c *gin.Context, into any) error {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("only one JSON object is allowed")
	}
	return nil
}

// answer writes the result of a request that another node can answer when this
// one does not lead.
func answer(c *gin.Context, result any, err error) {
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

// answerItself writes the result of a request that is about this very node.
func answerItself(c *gin.Context, result any, err error) {
	if err != nil {
		apierror.Write(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}
