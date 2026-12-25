package middleware

import (
	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
)

// RequireAvailable answers a request with the error of available while that
// returns one. It guards a route that the previous release does not have, and
// stands before the leader forwarding: a leader of that release would answer 404,
// which says something else.
func RequireAvailable(available func() error) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := available(); err != nil {
			apierror.Write(c, err)
			return
		}
		c.Next()
	}
}
