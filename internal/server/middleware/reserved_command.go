package middleware

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// maxLoggedCommand bounds the client-chosen command echoed in an audit line.
const maxLoggedCommand = 128

// ProducerCommandGrant resolves the event-type grant of the authenticated
// producer. Absent claims resolve to the empty grant, which creates no
// reserved command (fail closed).
func ProducerCommandGrant(c *gin.Context) commandgrant.Grant {
	if v, ok := c.Get("userClaims"); ok {
		if claims, ok := v.(*auth.Claims); ok && claims != nil {
			return commandgrant.FromEventTypes(claims.EventTypes)
		}
	}
	return commandgrant.Grant{}
}

// DenyReservedCreate refuses a create of a reserved cf- command the
// producer's grant does not name (CFP-122 contracts §8). It answers 403 with
// the stable event_type_not_allowed code and writes one secret-free audit
// line. extra adds fields to the body (for example the failing batch index).
func DenyReservedCreate(c *gin.Context, cmd domain.Command, extra gin.H) {
	logged := string(cmd)
	if len(logged) > maxLoggedCommand {
		logged = logged[:maxLoggedCommand]
	}
	slog.Default().Warn("reserved command create refused",
		"event", "codeq_reserved_command_create_denied",
		"route", routeLabel(c), "method", c.Request.Method,
		"tenantId", c.GetString("tenantID"), "command", logged)
	body := gin.H{errorBodyKey: CodeEventTypeNotAllow}
	for key, value := range extra {
		body[key] = value
	}
	c.AbortWithStatusJSON(http.StatusForbidden, body)
}
