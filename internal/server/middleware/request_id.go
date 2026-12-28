package middleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"github.com/gin-gonic/gin"
)

// maxRequestID is how many bytes the ID of a caller may have. Log lines and
// answers repeat it.
const maxRequestID = 128

// requestIDKey is the context key of the request ID. An unexported type keeps
// it from colliding with a key another package sets.
type requestIDKey struct{}

// RequestIDFromContext returns the request ID RequestIDMiddleware stored in
// ctx, or "" when there is none.
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// RequestIDMiddleware takes the caller's X-Request-Id, or generates one if there
// is none or it is too long. It echoes the ID on the response, and makes it
// available to handlers (gin key "request_id") and to code that only has the
// request context.
func RequestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		reqID := c.GetHeader("X-Request-Id")
		if reqID == "" || len(reqID) > maxRequestID {
			reqID = generate()
		}
		c.Writer.Header().Set("X-Request-Id", reqID)
		ctx := context.WithValue(c.Request.Context(), requestIDKey{}, reqID)
		c.Request = c.Request.WithContext(ctx)
		c.Set("request_id", reqID)
		c.Next()
	}
}

func generate() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(b)
}
