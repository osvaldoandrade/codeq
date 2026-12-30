package authclaims

import (
	"slices"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// The rule about the tokens that work on tasks (ADR 0030) is in this file, and
// nowhere else. The worker routes, the routes that take a producer or a worker
// and the worker stream all ask it, so a token is the same on each of them.
//
//	The token                                    Works on tasks  May claim
//	has eventTypes with a command or "*"         yes             what the list allows
//	has eventTypes that name nothing             no              nothing
//	has no eventTypes and names a worker scope   yes             every command that is not reserved
//	has no eventTypes and names no worker scope  no              nothing
//
// Claims.EventTypes is nil for a token without the claim, and never nil for one
// that has it. The two are different tokens: a list restricts, an empty one to
// nothing, and a token without a list is not restricted. So nothing here asks
// for the length of the list where it means to ask whether there is one.

// workerScopes are the scopes of the worker routes and of the worker stream.
var workerScopes = []string{
	auth.ScopeClaim, auth.ScopeHeartbeat, auth.ScopeAbandon, auth.ScopeNack, auth.ScopeResult,
}

// namesWorkerScope reports whether the scopes of the token name a worker
// scope. It is literal: what codeq:admin and the role ADMIN stand for on the
// administrative routes does not count.
func namesWorkerScope(claims *auth.Claims) bool {
	return slices.ContainsFunc(workerScopes, claims.HasScope)
}

// scopesDecide reports whether the scopes of the token alone say that it works
// on tasks: it has no claim eventTypes and names a worker scope.
//
// A binding-scoped token and a topic-controller token are never such tokens.
// Each has a contract of its own that names everything it may do, and that
// contract refuses it before anybody asks for its grant.
func scopesDecide(claims *auth.Claims) bool {
	return claims != nil && claims.EventTypes == nil && namesWorkerScope(claims) &&
		!RequiresBindingScope(claims) && !claims.HasScope(auth.ScopeTopicsManage)
}

// HasGrant reports whether the token may claim any command at all: its
// eventTypes name a command or the wildcard, or it has no eventTypes and names
// a worker scope. Grant says which commands.
func HasGrant(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.EventTypes != nil {
		return !commandgrant.None(claims.EventTypes)
	}
	return scopesDecide(claims)
}

// Grant returns the commands that the token may claim. Every path that claims
// asks it: the claim routes and the worker stream.
//
// A token with the claim eventTypes may claim what the list allows, which is
// nothing for a list that names nothing. A token without the claim that names a
// worker scope is not restricted: it may claim every command that is not
// reserved, and names the commands in each claim, as a token with "*" does. A
// reserved command always takes a token whose eventTypes name it.
//
// It is about claims. What a token may create is commandgrant.FromEventTypes of
// its eventTypes, which no scope widens.
func Grant(claims *auth.Claims) commandgrant.Grant {
	switch {
	case claims == nil:
		return commandgrant.Grant{}
	case claims.EventTypes != nil:
		return commandgrant.FromEventTypes(claims.EventTypes)
	case scopesDecide(claims):
		return commandgrant.Unrestricted()
	default:
		return commandgrant.Grant{}
	}
}

// IsWorker reports whether a token that the producer validator accepted may act
// as a worker. The worker routes and the worker stream both ask it, so a token
// is a worker on both or on neither.
//
// A token is a worker when it names a worker scope and has a grant, whatever
// its audience (ADR 0018 rule 6, as ADR 0030 amends it). It then acts with its
// own claims and with nothing more. The transports ask every worker token who
// the worker is.
//
// A binding-scoped token and a topic-controller token are never workers this
// way. Each has a contract of its own that names everything it may do.
func IsWorker(claims *auth.Claims) bool {
	if claims == nil || RequiresBindingScope(claims) || claims.HasScope(auth.ScopeTopicsManage) {
		return false
	}
	return namesWorkerScope(claims) && HasGrant(claims)
}

// NotAWorker is what a valid token lacks to work on tasks. Its text is what the
// worker routes and the worker stream tell the client, and they tell nothing
// else about a token.
type NotAWorker string

func (e NotAWorker) Error() string { return string(e) }

const (
	// NoCommands refuses a token whose claim eventTypes names no command: the
	// list is empty or holds blank entries only, or the claim is no list. Its
	// scopes do not help it, because the claim restricts it to nothing.
	NoCommands NotAWorker = "the eventTypes of the token name no command"
	// NoWorkerScope refuses a token that names no worker scope where it needs
	// one: it has no eventTypes, or the producer validator accepted it.
	NoWorkerScope NotAWorker = "the token has no worker scope"
	// NoScope refuses a token with a grant and without any scope.
	NoScope NotAWorker = "the token has no scope"
)

// Lacks returns what a token that the worker validator accepted lacks to work
// on tasks, and nil when it lacks nothing. The scope that one route or one
// message of the stream asks for is checked there.
//
// A token that the producer validator accepted works when IsWorker says so. One
// that does not lacks what Lacks says, or else NoWorkerScope.
func Lacks(claims *auth.Claims) error {
	switch {
	case !HasGrant(claims) && claims != nil && claims.EventTypes != nil:
		return NoCommands
	case !HasGrant(claims):
		return NoWorkerScope
	case len(claims.Scopes) == 0:
		return NoScope
	default:
		return nil
	}
}
