package middleware

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
)

// The fields that the answer rate_limited has next to its code and message.
const (
	fieldScope      = "scope"
	fieldOperation  = "operation"
	fieldRetryAfter = "retryAfterSeconds"
)

// RateLimit answers rate_limited when the tenant of the request sends more of op
// than it may. It runs behind authentication, which names the tenant, and behind
// leader forwarding, so that only the node that handles a request counts it.
func RateLimit(limits *ratelimit.API, op ratelimit.Operation) gin.HandlerFunc {
	return func(c *gin.Context) {
		refusal := limits.Take(c.Request.Context(), op, GetTenantID(c))
		if refusal == nil {
			c.Next()
			return
		}
		c.Header("Retry-After", strconv.Itoa(refusal.RetryAfterSeconds))
		apierror.Write(c, refusal.Err(), gin.H{
			fieldScope:      op.Scope,
			fieldOperation:  op.Name,
			fieldRetryAfter: refusal.RetryAfterSeconds,
		})
	}
}
