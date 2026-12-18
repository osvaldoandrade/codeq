// Package commandgrant decides which task commands a worker's event-type
// grant may claim. It is the single rule every claim path (HTTP claim,
// HTTP batch claim and the gRPC worker stream) applies.
//
// Commands beginning with ReservedPrefix carry per-tenant platform tasks
// (cf-logs, cf-communications). A Wildcard grant never matches them: only a
// grant that names the command exactly may claim it (platform ADR-0032 §4.8).
package commandgrant

import (
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// Wildcard is the event type that grants every non-reserved command.
	// Legacy producer tokens promoted to worker sessions carry it.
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

// FromEventTypes resolves a token's event types. Wildcard sets the wildcard
// bit; every other non-empty entry is an exact command name, deduplicated in
// order of first appearance.
func FromEventTypes(eventTypes []string) Grant {
	g := Grant{named: make(map[domain.Command]struct{}, len(eventTypes))}
	for _, ev := range eventTypes {
		if ev == Wildcard {
			g.wildcard = true
			continue
		}
		if ev == "" {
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

// Wildcard reports whether the grant holds the wildcard event type.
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
