package middleware

import (
	"log/slog"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

// Deprecated tells the callers of a route that a later release removes it. Every
// answer gets the Deprecation header of RFC 9745, with the time since when the
// route is deprecated, and a link to page, which says what to use instead.
//
// It stands before whatever can refuse a request, the authentication included,
// so a refusal has both headers too.
func Deprecated(since time.Time, page string) gin.HandlerFunc {
	// A date of a structured field (RFC 9651) is "@" and the Unix time.
	deprecation := "@" + strconv.FormatInt(since.Unix(), 10)
	link := "<" + page + `>; rel="deprecation"; type="text/html"`
	return func(c *gin.Context) {
		c.Writer.Header().Set("Deprecation", deprecation)
		c.Writer.Header().Add("Link", link)
		c.Next()
	}
}

// WarnFirstUse logs message when the first request gets this far, and never
// again: one line says that somebody depends on the route, and a line per
// request would fill the log. Routes that share the handler share the line. It
// stands behind the authentication and the scope check, so that a request which
// may not use the route does not take the line away from one that may.
//
// The line has the route as it is registered and the ID of the request, and
// nothing of the token, the path or the body.
func WarnFirstUse(logger *slog.Logger, message string) gin.HandlerFunc {
	var used atomic.Bool
	return func(c *gin.Context) {
		if used.CompareAndSwap(false, true) {
			id := c.GetString("request_id")
			logger.WarnContext(c.Request.Context(), message, "event", "codeq_deprecated_route",
				"method", c.Request.Method, "route", routeLabel(c), "requestId", id[:min(len(id), maxLoggedRequestID)])
		}
		c.Next()
	}
}
