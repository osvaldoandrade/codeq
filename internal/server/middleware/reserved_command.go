package middleware

import (
	"log/slog"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// maxLoggedCommand bounds the client-chosen command echoed in an audit line.
const maxLoggedCommand = 128

// ProducerCommandGrant resolves the event-type grant of the authenticated
// producer. Absent claims resolve to the empty grant, which creates no
// reserved command (fail closed).
func ProducerCommandGrant(c *gin.Context) commandgrant.Grant {
	if claims := producerClaims(c); claims != nil {
		return commandgrant.FromEventTypes(claims.EventTypes)
	}
	return commandgrant.Grant{}
}

// DenyReservedCreate refuses a create of a reserved cf- command the
// producer's grant does not name (CFP-122 contracts §8). It answers with
// domain.ErrEventTypeNotAllowed and writes one secret-free audit line. extra
// adds fields to the body (for example the failing batch index).
func DenyReservedCreate(c *gin.Context, cmd domain.Command, extra ...gin.H) {
	denyReserved(c, "reserved command create refused", "codeq_reserved_command_create_denied", cmd, extra...)
}

// DenyReservedCancel refuses to cancel a task of a reserved cf- command that the
// caller may not create either, like DenyReservedCreate.
func DenyReservedCancel(c *gin.Context, cmd domain.Command) {
	denyReserved(c, "reserved command cancel refused", "codeq_reserved_command_cancel_denied", cmd)
}

func denyReserved(c *gin.Context, message, event string, cmd domain.Command, extra ...gin.H) {
	logged := string(cmd)
	if len(logged) > maxLoggedCommand {
		logged = logged[:maxLoggedCommand]
	}
	slog.Default().Warn(message,
		"event", event,
		"route", routeLabel(c), "method", c.Request.Method,
		"tenantId", c.GetString("tenantID"), "command", logged)
	apierror.Write(c, domain.ErrEventTypeNotAllowed, extra...)
}
