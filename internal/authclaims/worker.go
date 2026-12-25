package authclaims

import (
	"slices"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// workerScopes are the scopes of the worker routes and of the worker stream.
var workerScopes = []string{
	auth.ScopeClaim, auth.ScopeHeartbeat, auth.ScopeAbandon,
	auth.ScopeNack, auth.ScopeResult, auth.ScopeSubscribe,
}

// IsWorker reports whether a token that the producer validator accepted may act
// as a worker. The worker routes and the worker stream both ask it, so a token
// is a worker on both or on neither.
//
// A token is a worker when it carries what every worker token carries, a
// worker scope and a command grant, whatever its audience (ADR 0018 rule 6).
// It then acts with its own claims and with nothing more. The transports ask
// every worker token who the worker is.
//
// A binding-scoped token and a topic-controller token are never workers this
// way. Each has a contract of its own that names everything it may do.
func IsWorker(claims *auth.Claims) bool {
	if claims == nil || RequiresBindingScope(claims) || claims.HasScope(auth.ScopeTopicsManage) {
		return false
	}
	return slices.ContainsFunc(workerScopes, claims.HasScope) && !commandgrant.None(claims.EventTypes)
}
