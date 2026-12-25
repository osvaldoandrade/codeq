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

// promotedIssuer is the issuer of the claims allowProducerAsWorker makes up.
const promotedIssuer = "producer"

// WorkerClaims returns the claims under which a token that the producer
// validator accepted acts as a worker, or nil when it may not. The worker
// routes and the worker stream both ask it, so a token is a worker on both or
// on neither.
//
// A token is a worker when it carries what every worker token carries, a
// worker scope and a command grant, whatever its audience (ADR 0018 rule 6).
// It then acts with its own claims and with nothing more. The transports ask
// every worker token who the worker is.
//
// promote is the setting allowProducerAsWorker, the older and wider way: every
// token gets all the worker scopes and the wildcard grant, issued to audience.
// The setting adds to what a worker token may do and never takes from it, so
// the commands such a token names stay, next to the wildcard that covers no
// reserved cf- command. A token without a worker scope keeps none: its event
// types say what it may create, not what it may claim.
//
// A binding-scoped token and a topic-controller token are never workers this
// way. Each has a contract of its own that names everything it may do.
func WorkerClaims(claims *auth.Claims, promote bool, audience string) *auth.Claims {
	if claims == nil || RequiresBindingScope(claims) || claims.HasScope(auth.ScopeTopicsManage) {
		return nil
	}
	worker := isWorker(claims)
	if !promote {
		if worker {
			return claims
		}
		return nil
	}
	promoted := *claims
	promoted.Issuer = promotedIssuer
	promoted.Audience = []string{audience}
	promoted.Scopes = slices.Clone(workerScopes)
	promoted.EventTypes = []string{commandgrant.Wildcard}
	if worker {
		promoted.EventTypes = append(promoted.EventTypes, claims.EventTypes...)
	}
	return &promoted
}

// isWorker reports whether a token has a worker scope and a grant that covers
// at least one command.
func isWorker(claims *auth.Claims) bool {
	return slices.ContainsFunc(workerScopes, claims.HasScope) &&
		!commandgrant.FromEventTypes(claims.EventTypes).Empty()
}
