package middleware

import (
	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// identityKey is set on a request that AnyTokenMiddleware let through.
const identityKey = "identity"

// Identity is who a token speaks for, as the server reads the token.
type Identity struct {
	Claims   *auth.Claims
	TenantID string
	// Role is the role claim in upper case, or empty when the token has none.
	// It is never the one of a request header.
	Role string
}

// AnyTokenMiddleware lets every valid token through, whatever it may do. It is
// for the route that tells callers what their token says, and for no route that
// reads or changes anything: it also accepts the token of a topic controller,
// which its authority has not confirmed, and it asks for no scope.
//
// The producer validator is asked first. The administrative routes go by its
// claims, and the static provider can give one token other claims as a worker.
func AnyTokenMiddleware(producerValidator, workerValidator auth.Validator) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := validateAny(c, producerValidator, workerValidator)
		if err != nil {
			abortAuthFailure(c, err)
			return
		}
		if !authorizeBindingScope(c, claims) {
			return
		}
		tenantID, err := extractTenantID(claims)
		if err != nil {
			apierror.Write(c, errTenantClaims)
			return
		}
		c.Set(identityKey, Identity{Claims: claims, TenantID: tenantID, Role: authclaims.Role(claims)})
		c.Next()
	}
}

// validateAny returns the claims of the first validator that accepts the token
// of the request. When none does, a validator that could not decide wins over
// one that refused (ADR 0014).
func validateAny(c *gin.Context, validators ...auth.Validator) (*auth.Claims, error) {
	header := c.GetHeader("Authorization")
	refusals := make([]error, 0, len(validators))
	for _, validator := range validators {
		claims, err := validateWith(c.Request.Context(), validator, header)
		if err == nil {
			return claims, nil
		}
		refusals = append(refusals, err)
	}
	return nil, auth.PreferUnavailable(refusals...)
}

// GetIdentity returns what AnyTokenMiddleware read from the token.
func GetIdentity(c *gin.Context) (Identity, bool) {
	v, _ := c.Get(identityKey)
	identity, ok := v.(Identity)
	return identity, ok
}
