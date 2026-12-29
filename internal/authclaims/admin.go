package authclaims

import (
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// AdminRole is the role of a token that administers its tenant.
const AdminRole = "ADMIN"

// Role returns the role that the token names, in upper case, or "" when it names
// none.
func Role(claims *auth.Claims) string {
	if claims == nil {
		return ""
	}
	role, _ := claims.Raw["role"].(string)
	return strings.ToUpper(strings.TrimSpace(role))
}

// IsAdmin reports whether the token administers its tenant: by the scope
// codeq:admin or by its role (ADR 0018 rule 4).
func IsAdmin(claims *auth.Claims) bool {
	return claims.HasScope(auth.ScopeAdmin) || Role(claims) == AdminRole
}
