package middleware

import (
	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/upcoming"
)

// WarnUpcoming tells the operator when a check of the upcoming package finds
// that v0.6.0 will refuse this request. The request goes on as before.
func WarnUpcoming(c *gin.Context, refusals ...upcoming.Refusal) {
	for _, refusal := range refusals {
		// Nearly every request passes every check and stops here, before the
		// lookups in the context.
		if refusal.Kind != "" {
			upcoming.Report(requestLogger(c), routeLabel(c), GetTenantID(c), refusal)
		}
	}
}
