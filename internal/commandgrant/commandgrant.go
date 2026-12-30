// Package commandgrant decides which task commands a token's event-type
// grant may claim or create. It is the single rule every claim path (HTTP
// claim, HTTP batch claim and the gRPC worker stream) and every create path
// (HTTP create and batch create, the gRPC producer stream and schedule
// upserts) applies.
//
// Commands beginning with ReservedPrefix carry per-tenant platform tasks
// (cf-logs, cf-communications). A Wildcard grant never matches them: only a
// grant that names the command exactly may claim (platform ADR-0032 §4.8) or
// create (CFP-122 contracts §8, access-security finding 7) one.
package commandgrant

import (
	"slices"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// Wildcard is the event type that grants every non-reserved command.
	Wildcard = "*"
	// ReservedPrefix marks platform commands a Wildcard grant never matches.
	ReservedPrefix = "cf-"
)

// IsReserved reports whether cmd is a platform command. It fails closed:
// surrounding space and letter case do not hide the prefix.
func IsReserved(cmd domain.Command) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(string(cmd))), ReservedPrefix)
}

// Grant is a worker's resolved event-type grant.
type Grant struct {
	wildcard bool
	explicit []domain.Command
	named    map[domain.Command]struct{}
}

// None reports whether event types grant no command: there are none, or only
// blank ones, which grant nothing. It does not tell a token without the claim
// from one whose claim is an empty list: authclaims.HasGrant does.
func None(eventTypes []string) bool {
	return !slices.ContainsFunc(eventTypes, func(ev string) bool { return !isBlank(ev) })
}

func isBlank(name string) bool { return strings.TrimSpace(name) == "" }

// FromEventTypes resolves a token's event types. Wildcard sets the wildcard
// bit; every other entry that is not blank is an exact command name,
// deduplicated in order of first appearance.
func FromEventTypes(eventTypes []string) Grant {
	g := Grant{named: make(map[domain.Command]struct{}, len(eventTypes))}
	for _, ev := range eventTypes {
		if ev == Wildcard {
			g.wildcard = true
			continue
		}
		if isBlank(ev) {
			continue
		}
		cmd := domain.Command(ev)
		if _, dup := g.named[cmd]; dup {
			continue
		}
		g.named[cmd] = struct{}{}
		g.explicit = append(g.explicit, cmd)
	}
	return g
}

// Unrestricted returns the grant of a worker token that has no claim
// eventTypes: the wildcard without a list. It covers every command that is not
// reserved and names none, so a claim under it names its commands. A reserved
// command has to be named in eventTypes, so this grant never covers one.
func Unrestricted() Grant { return Grant{wildcard: true} }

// Wildcard reports whether the grant covers every command that is not
// reserved: it holds the wildcard event type, or it is Unrestricted.
func (g Grant) Wildcard() bool { return g.wildcard }

// Explicit returns a copy of the exactly named commands, in grant order.
func (g Grant) Explicit() []domain.Command {
	if len(g.explicit) == 0 {
		return nil
	}
	return append([]domain.Command(nil), g.explicit...)
}

// Allows reports whether the grant may claim cmd: an exact name always
// matches; the wildcard matches only a non-reserved command.
func (g Grant) Allows(cmd domain.Command) bool {
	if _, ok := g.named[cmd]; ok {
		return true
	}
	return g.wildcard && !IsReserved(cmd)
}

// AllowsAll reports whether the grant may claim every requested command.
func (g Grant) AllowsAll(requested []domain.Command) bool {
	for _, cmd := range requested {
		if !g.Allows(cmd) {
			return false
		}
	}
	return true
}

// ForClaim returns the commands a claim is for: the ones it requests or, when
// it requests none, the ones the grant names. A blank entry requests nothing.
// The result is empty when neither names a command: the wildcard covers
// commands and names none.
func (g Grant) ForClaim(requested []domain.Command) []domain.Command {
	blank := func(cmd domain.Command) bool { return isBlank(string(cmd)) }
	if slices.ContainsFunc(requested, blank) {
		requested = slices.DeleteFunc(slices.Clone(requested), blank)
	}
	if len(requested) == 0 {
		return g.Explicit()
	}
	return requested
}

// Filter returns, in order, the requested commands the grant allows after
// trimming space, dropping blanks and every command the grant does not allow.
func (g Grant) Filter(requested []domain.Command) []domain.Command {
	out := make([]domain.Command, 0, len(requested))
	for _, cmd := range requested {
		cmd = domain.Command(strings.TrimSpace(string(cmd)))
		if cmd == "" || !g.Allows(cmd) {
			continue
		}
		out = append(out, cmd)
	}
	return out
}

// MayCreate reports whether a producer holding the grant may create a task
// with cmd. A non-reserved command is not restricted by the grant (legacy
// producer tokens carry no event types; binding tokens are restricted by
// their own Publish rule). A reserved command needs a grant that names it
// exactly: the Wildcard, an empty grant and every admin role or scope never
// create one, so a tenant-held codeq:admin token cannot forge platform tasks.
func (g Grant) MayCreate(cmd domain.Command) bool {
	if !IsReserved(cmd) {
		return true
	}
	_, ok := g.named[cmd]
	return ok
}
