package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
)

// LimitBody refuses a request body over limit bytes with payload_too_large.
// It runs before the leader forwarder, so every node applies its own limit
// first and a leader and a follower answer alike.
//
// A body that announces its size is refused before any of it is read. Any
// other body is cut at the limit, and whoever reads it, the forwarder or the
// handler, gives the same answer through apierror.Body.
func LimitBody(limit int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.ContentLength > limit {
			apierror.Write(c, limits.BodyTooLarge(limit))
			return
		}
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		}
		c.Next()
	}
}
