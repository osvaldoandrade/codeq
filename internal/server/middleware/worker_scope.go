package middleware

import (
	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// RequireWorkerScope refuses a worker token without the given scope.
func RequireWorkerScope(scope string) gin.HandlerFunc {
	missing := domain.ErrForbidden.Withf("the token lacks the scope %s", scope)
	return func(c *gin.Context) {
		claims, ok := GetWorkerClaims(c)
		if !ok || claims == nil {
			apierror.Write(c, domain.ErrUnauthorized)
			return
		}
		if !claims.HasScope(scope) {
			apierror.Write(c, missing)
			return
		}
		c.Next()
	}
}
