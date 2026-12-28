// Package audit puts the administrative routes of the HTTP API behind the audit
// trail and lists the trail.
package audit

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Trail is the transport-owned boundary of the audit trail.
type Trail interface {
	Open(audit.Subject) *audit.Entry
	Finish(context.Context, *audit.Entry, audit.Answer)
	List(context.Context, audit.Query) (audit.Page, error)
}

// Actions names the action of every administrative write: by the path of the
// route as it is registered, "/v1/codeq/admin/topics/:topicName", and by its
// method.
type Actions map[string]map[string]audit.Action

// Record returns the middleware that every administrative route runs behind. It
// opens an audit entry for each write, puts it in the context of the request
// and, once the request was answered, lets trail write what became of it. A
// read passes through.
//
// It belongs right after the check of the scope: a request without the scope
// never reaches an action and leaves no record.
func Record(trail Trail, actions Actions) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodGet {
			c.Next()
			return
		}
		ctx := c.Request.Context()
		entry := trail.Open(subjectOf(c, actions))
		c.Request = c.Request.WithContext(audit.NewContext(ctx, entry))
		returned := false
		defer func() { trail.Finish(ctx, entry, answerOf(c, returned)) }()
		c.Next()
		returned = true
	}
}

// subjectOf reads who does what to what.
func subjectOf(c *gin.Context, actions Actions) audit.Subject {
	action := actions[c.FullPath()][c.Request.Method]
	if action == "" {
		// A write that nobody named leaves a record all the same. The test
		// over the registered routes fails until it has an action.
		action = audit.Action(c.Request.Method + " " + c.FullPath())
	}
	return audit.Subject{
		TenantID:  middleware.GetTenantID(c),
		Actor:     middleware.Subject(c),
		Action:    action,
		Target:    targetOf(c),
		RequestID: c.GetString("request_id"),
	}
}

// targetOf joins the parameters of the path, "billing" for
// /admin/topics/billing. It is empty for an action on the whole tenant.
func targetOf(c *gin.Context) string {
	names := make([]string, len(c.Params))
	for i, param := range c.Params {
		names[i] = strings.TrimSpace(param.Value)
	}
	return strings.Join(names, "/")
}

// answerOf reads how the request ended. returned is false when its handler
// panicked.
func answerOf(c *gin.Context, returned bool) audit.Answer {
	code, failed := apierror.Answered(c)
	switch {
	case !returned || failed && code == "":
		return audit.Answer{Cut: true}
	case leaderforward.Relayed(c):
		return audit.Answer{Relayed: true}
	case !failed && c.Writer.Status() >= http.StatusBadRequest:
		// An error that apierror did not write says nothing about its reason.
		return audit.Answer{Code: domain.ErrInternal.Code}
	default:
		return audit.Answer{Code: code}
	}
}
