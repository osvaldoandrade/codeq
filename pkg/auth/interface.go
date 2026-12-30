package auth

import (
	"context"
	"time"
)

// Claims represents authentication token claims
type Claims struct {
	Subject   string
	Email     string
	Issuer    string
	Audience  []string
	ExpiresAt time.Time
	IssuedAt  time.Time
	Scopes    []string
	// EventTypes are the commands that the token names in its claim
	// eventTypes. Whether it is nil matters, and its length alone does not say
	// it:
	//
	//   - nil: the token has no such claim. Its scopes decide whether it works
	//     on tasks: one that names a worker scope claims every command that is
	//     not reserved.
	//   - not nil: the token has the claim, and claims the commands in the list
	//     and no other. An empty list names none, so the token claims nothing,
	//     whatever its scopes.
	//
	// A validator sets it to a list, empty or not, whenever the token has the
	// claim, also when it cannot read the claim. Code that copies Claims keeps
	// nil as nil and an empty list as an empty list.
	EventTypes []string
	Raw        map[string]any
}

// HasScope checks if the claims contain a specific scope
func (c *Claims) HasScope(scope string) bool {
	if c == nil {
		return false
	}
	for _, s := range c.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Validator validates authentication tokens
type Validator interface {
	Validate(token string) (*Claims, error)
}

// ContextValidator is implemented by validators that may wait on a remote
// dependency (for example a JWKS refresh) and stop waiting when the request
// context ends. A wait abandoned this way is never an acceptance.
type ContextValidator interface {
	Validator
	ValidateContext(ctx context.Context, token string) (*Claims, error)
}

// ValidateContext validates token with v, honoring ctx when v implements
// ContextValidator; other validators do not wait and ignore ctx.
func ValidateContext(ctx context.Context, v Validator, token string) (*Claims, error) {
	if cv, ok := v.(ContextValidator); ok {
		return cv.ValidateContext(ctx, token)
	}
	return v.Validate(token)
}
