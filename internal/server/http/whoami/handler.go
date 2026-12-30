// Package whoami tells callers what the server reads in their token.
package whoami

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// answer is what a token says. It holds nothing that the caller could not read
// in the token, and does not say what the scopes open: docs/security/scopes.md
// does.
type answer struct {
	Subject  string `json:"subject,omitempty"`
	Email    string `json:"email,omitempty"`
	TenantID string `json:"tenantId"`
	Role     string `json:"role,omitempty"`
	// Scopes is a list even when it is empty.
	Scopes []string `json:"scopes"`
	// EventTypes is left out for a token without the claim eventTypes, and is a
	// list, also an empty one, for a token that has it. The two are different
	// tokens: an empty list restricts a token to no command, and a token
	// without the claim is not restricted to a list.
	EventTypes []string   `json:"eventTypes,omitzero"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
}

// Handle answers GET /v1/codeq/whoami. It belongs behind
// middleware.AnyTokenMiddleware.
func Handle(c *gin.Context) {
	identity, ok := middleware.GetIdentity(c)
	if !ok {
		apierror.Write(c, domain.ErrUnauthorized)
		return
	}
	c.JSON(http.StatusOK, describe(identity))
}

func describe(identity middleware.Identity) answer {
	claims := identity.Claims
	return answer{
		Subject:    claims.Subject,
		Email:      claims.Email,
		TenantID:   identity.TenantID,
		Role:       identity.Role,
		Scopes:     list(claims.Scopes),
		EventTypes: claims.EventTypes,
		ExpiresAt:  expiry(claims),
	}
}

// list keeps a missing list from becoming null.
func list(values []string) []string { return append([]string{}, values...) }

// expiry returns nil for a token that does not end, such as one of the static
// provider.
func expiry(claims *auth.Claims) *time.Time {
	if claims.ExpiresAt.IsZero() {
		return nil
	}
	at := claims.ExpiresAt.UTC()
	return &at
}
