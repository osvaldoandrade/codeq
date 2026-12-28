package middleware

import (
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"
)

// maxLoggedMethod is longer than every method a route has.
const maxLoggedMethod = 16

// AccessLogMiddleware writes one line for every request, once it is answered. It
// goes in front of all others, so that it sees the answer to a request whose
// handler panicked.
//
// The line says nothing about what the request carried. A path, a query, a header
// and a body can hold tokens, task IDs and payloads, so it has the pattern of the
// route instead. The request ID is the one thing in it that a client can choose.
func AccessLogMiddleware(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		logger.LogAttrs(c.Request.Context(), slog.LevelInfo, "request",
			slog.String("event", "codeq_request"),
			slog.String("method", cut(c.Request.Method, maxLoggedMethod)),
			slog.String("route", routeLabel(c)),
			slog.Int("status", c.Writer.Status()),
			slog.Float64("durationMs", float64(time.Since(start).Microseconds())/1000),
			slog.String("tenantId", c.GetString("tenantID")),
			slog.String("requestId", loggedRequestID(c)),
		)
	}
}

// loggedRequestID is the request ID as the log has it. A client can send one of
// any length.
func loggedRequestID(c *gin.Context) string {
	return cut(c.GetString("request_id"), maxLoggedRequestID)
}

func cut(s string, limit int) string { return s[:min(len(s), limit)] }
