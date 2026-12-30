package adminclient

import (
	"context"
	"net/http"
	"time"
)

// Identity is what the server reads in a token.
type Identity struct {
	Subject  string   `json:"subject,omitempty"`
	Email    string   `json:"email,omitempty"`
	TenantID string   `json:"tenantId"`
	Role     string   `json:"role,omitempty"`
	Scopes   []string `json:"scopes"`
	// EventTypes is nil for a token without the claim eventTypes: its scopes
	// decide whether it works on tasks, and it claims every command that is not
	// reserved. It is a list, also an empty one, for a token that has the claim:
	// such a token claims the commands in the list and no other.
	EventTypes []string `json:"eventTypes,omitzero"`
	// ExpiresAt is nil for a token that does not end.
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// WhoAmI returns what the server reads in the token. It is the cheapest way to find
// out whether the server answers and accepts the token, and takes the token of a
// producer and of a worker as well.
func (c *Client) WhoAmI(ctx context.Context) (*Identity, error) {
	return fetch[Identity](ctx, c, request(http.MethodGet, "/v1/codeq/whoami"))
}
