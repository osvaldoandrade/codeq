package authclaims

import (
	"errors"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// ErrTopicControllerNotAllowed refuses the gRPC streams to a topic-controller
// token.
var ErrTopicControllerNotAllowed = errors.New("a topic-controller token opens no stream")

// RefusedOnStream returns the error for a valid token whose own contract keeps
// it off the gRPC streams, and nil for every other token. The producer stream
// and the worker stream both ask it, whichever validator accepted the token.
func RefusedOnStream(claims *auth.Claims) error {
	switch {
	case RequiresBindingScope(claims):
		// Binding-scoped tokens are HTTP-only (platform ADR-0022 C1.2).
		return ErrStreamNotAllowed
	case claims.HasScope(auth.ScopeTopicsManage):
		// The topic controller works on topics and nothing else
		// (docs/platform-topic-authority.md).
		return ErrTopicControllerNotAllowed
	default:
		return nil
	}
}
