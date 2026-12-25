package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// adminRole is the role of a token that administers its tenant.
const adminRole = "ADMIN"

// RequireScope lets a request through when its token holds one of the scopes
// in anyOf. codeq:admin and the role ADMIN hold every scope but codeq:operator,
// which nothing implies (ADR 0018 rules 4 and 5).
//
// The token was accepted before, so the answer is forbidden, never
// unauthorized: another attempt with the same token cannot succeed.
func RequireScope(anyOf ...string) gin.HandlerFunc {
	missing := missingScope(anyOf...)
	return func(c *gin.Context) {
		for _, scope := range anyOf {
			if holdsScope(c, scope) {
				c.Next()
				return
			}
		}
		apierror.Write(c, missing)
	}
}

// holdsScope reports whether the caller holds scope, by itself or as an
// administrator.
func holdsScope(c *gin.Context, scope string) bool {
	switch scope {
	case auth.ScopeOperator:
		return producerClaims(c).HasScope(scope)
	case auth.ScopeTopicsManage:
		// The claim alone grants nothing: AuthMiddleware asks the authority
		// about each request that carries it.
		return isAdmin(c) || c.GetBool(topicControllerKey)
	default:
		return isAdmin(c) || producerClaims(c).HasScope(scope)
	}
}

// isAdmin reports whether the caller administers its tenant: by the scope
// codeq:admin or by its role, as AuthMiddleware resolved it.
func isAdmin(c *gin.Context) bool {
	return producerClaims(c).HasScope(auth.ScopeAdmin) || c.GetString("userRole") == adminRole
}

// producerClaims returns the claims AuthMiddleware accepted, or nil. A nil
// *auth.Claims holds no scope.
func producerClaims(c *gin.Context) *auth.Claims {
	v, _ := c.Get("userClaims")
	claims, _ := v.(*auth.Claims)
	return claims
}

// missingScope is the answer to a valid token that holds none of the scopes in
// anyOf.
func missingScope(anyOf ...string) *domain.Error {
	return domain.ErrForbidden.Withf("the token lacks the scope %s", strings.Join(anyOf, " or "))
}
