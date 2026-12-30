package middleware

import (
	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
)

// RequireAvailable answers a request with the error of available while that
// returns one. It stands before the leader forwarding: the node that got the
// request says itself why the route does nothing now.
func RequireAvailable(available func() error) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := available(); err != nil {
			apierror.Write(c, err)
			return
		}
		c.Next()
	}
}
