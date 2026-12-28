package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// adminRole is the role of a token that administers its tenant.
	adminRole = "ADMIN"

	// allTenantsParam is the query parameter that asks a route to answer for
	// every tenant.
	allTenantsParam = "allTenants"
	// allTenantsKey is set on a request that may be answered so.
	allTenantsKey = "allTenants"
)

var errInvalidAllTenants = domain.ErrInvalidRequest.Withf("invalid '" + allTenantsParam + "' (use true or false)")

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

// IfScope runs then for a request whose token holds scope, by itself or as an
// administrator, on a route that is open to others too. It refuses nobody.
func IfScope(scope string, then gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if holdsScope(c, scope) {
			then(c)
		}
	}
}

// OperatorForAllTenants guards a route that can also answer for every tenant.
// A request with ?allTenants=true needs codeq:operator, whatever else its token
// holds, and the handler learns from AllTenants that it may look past the
// tenant of the caller. Every other request is for oneTenant to decide.
func OperatorForAllTenants(oneTenant gin.HandlerFunc) gin.HandlerFunc {
	missing := missingScope(auth.ScopeOperator)
	return func(c *gin.Context) {
		all, err := wantsAllTenants(c)
		switch {
		case err != nil:
			apierror.Write(c, err)
		case !all:
			oneTenant(c)
		case !holdsScope(c, auth.ScopeOperator):
			apierror.Write(c, missing)
		default:
			c.Set(allTenantsKey, true)
			c.Next()
		}
	}
}

// AllTenants reports whether the request may be answered for every tenant: it
// asked for that, and OperatorForAllTenants let it through.
func AllTenants(c *gin.Context) bool { return c.GetBool(allTenantsKey) }

// wantsAllTenants reads the parameter. A value that is neither true nor false
// is an error, so nobody takes the queues of one tenant for those of all.
func wantsAllTenants(c *gin.Context) (bool, error) {
	switch value, given := c.GetQuery(allTenantsParam); {
	case !given || value == "false":
		return false, nil
	case value == "true":
		return true, nil
	default:
		return false, errInvalidAllTenants
	}
}

// MayCancel reports whether the caller may cancel a task of cmd (ADR 0019):
// whoever may create the task, and whoever holds codeq:tasks:cancel, by itself or
// as an administrator. That the task belongs to the caller's tenant, and to the
// topic of a binding-scoped token, is for the handler to check.
func MayCancel(c *gin.Context, cmd domain.Command) bool {
	return ProducerCommandGrant(c).MayCreate(cmd) || holdsScope(c, auth.ScopeTasksCancel)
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

// Subject returns the subject of the token of a producer or an administrator, or
// "" when the token names none.
func Subject(c *gin.Context) string {
	if claims := producerClaims(c); claims != nil {
		return claims.Subject
	}
	return ""
}

// missingScope is the answer to a valid token that holds none of the scopes in
// anyOf.
func missingScope(anyOf ...string) *domain.Error {
	return domain.ErrForbidden.Withf("the token lacks the scope %s", strings.Join(anyOf, " or "))
}
