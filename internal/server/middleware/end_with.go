package middleware

import (
	"context"

	"github.com/gin-gonic/gin"
)

// EndWith ends the context of a request when other ends. It is for a route whose
// answer goes on for as long as its client reads.
func EndWith(other context.Context) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, end := context.WithCancel(c.Request.Context())
		defer end()
		defer context.AfterFunc(other, end)()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
