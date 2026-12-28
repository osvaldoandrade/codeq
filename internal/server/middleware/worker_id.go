package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// HeaderWorkerID names the worker that a request to a worker route is from.
	HeaderWorkerID = "X-Worker-Id"

	workerIDKey = "workerID"
)

var errWorkerID = domain.ErrInvalidRequest.Withf("invalid header '%s' (use 1 to %d printable ASCII characters)", HeaderWorkerID, domain.MaxWorkerIDLength)

// NameWorker reads the header X-Worker-Id, so that processes that share a token are
// workers of their own. The name is a label inside the tenant of the token (ADR 0018
// rule 2) and means what worker_id means in the Hello of a stream.
//
// The header counts once enabled says so, and never if enabled is nil. A node of the
// release before drops it when it forwards a request, so the holder of a lease would
// depend on the way to the leader.
//
// It never counts for a binding-scoped token, which may work on the tasks of its
// subject and on no others (ADR 0003).
func NameWorker(enabled func() bool) gin.HandlerFunc {
	if enabled == nil {
		enabled = func() bool { return false }
	}
	return func(c *gin.Context) {
		names := c.Request.Header.Values(HeaderWorkerID)
		if _, bound := GetBindingScope(c); len(names) == 0 || bound || !enabled() {
			c.Next()
			return
		}
		name := strings.TrimSpace(names[0])
		if !domain.ValidWorkerID(name) {
			apierror.Write(c, errWorkerID)
			return
		}
		c.Set(workerIDKey, name)
		c.Next()
	}
}

// GetWorkerID returns the worker the request is from, who holds the leases of what it
// claims: the one its header names, or else the subject of its token.
func GetWorkerID(c *gin.Context) (string, bool) {
	if name := c.GetString(workerIDKey); name != "" {
		return name, true
	}
	claims, ok := GetWorkerClaims(c)
	if !ok || claims == nil {
		return "", false
	}
	return claims.Subject, true
}
