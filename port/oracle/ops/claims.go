//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/auth/static"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// claims returns a field that holds the claims of a token, as the JWT has them.
func (a Args) claims(i int) *auth.Claims { return buildClaims(decoded[jwt.MapClaims](a, i)) }

// commands returns the fields from i on as commands.
func (a Args) commands(i int) []domain.Command {
	names := a.Rest(i)
	commands := make([]domain.Command, 0, len(names))
	for _, name := range names {
		commands = append(commands, domain.Command(name))
	}
	return commands
}

// grant returns a field that holds a list of event types, or null for the grant of
// everything that is not reserved.
func (a Args) grant(i int) commandgrant.Grant {
	if names := decoded[[]string](a, i); names != nil {
		return commandgrant.FromEventTypes(names)
	}
	return commandgrant.Unrestricted()
}

// read is what the server takes from a token. The names of its fields are those of
// auth.Claims, and a time is its seconds since 1970 and its nanoseconds, or null when the
// token has none.
type read struct {
	Subject, Email, Issuer string
	Audience, Scopes       []string
	ExpiresAt, IssuedAt    []int64
	EventTypes             []string
}

func moment(t time.Time) []int64 {
	if t.IsZero() {
		return nil
	}
	return []int64{t.Unix(), int64(t.Nanosecond())}
}

var claimsOps = []Op{
	{
		Name: "token.claims", In: "claims", Out: "read", From: "pkg/auth/jwks.buildClaims",
		Do: func(in Args) Answer {
			c := in.claims(0)
			return ok(encoded(read{c.Subject, c.Email, c.Issuer, c.Audience, c.Scopes, moment(c.ExpiresAt), moment(c.IssuedAt), c.EventTypes}))
		},
	},
	{
		Name: "token.static", In: "config token", Out: "read", From: "pkg/auth/static.NewValidatorFromJSON and its Validate",
		Do: staticToken,
	},
	{
		Name: "token.keys", In: "document", Out: "outcome kid algorithm modulus exponent...", From: "pkg/auth/jwks.parseKeySet; the keys are in the order of their kid",
		Do: keysOfDocument,
	},
	{
		Name: "token.tenant", In: "claims", Out: "tenant", From: "internal/authclaims.ResolveTenantID",
		Do: func(in Args) Answer { return result(authclaims.ResolveTenantID(in.claims(0))) },
	},
	{
		Name: "token.role", In: "claims", Out: "role admin bound", From: "internal/authclaims.Role, internal/authclaims.IsAdmin, internal/authclaims.RequiresBindingScope",
		Do: func(in Args) Answer {
			c := in.claims(0)
			return ok(authclaims.Role(c), authclaims.IsAdmin(c), authclaims.RequiresBindingScope(c))
		},
	},
	{
		Name: "token.worker", In: "claims", Out: "worker lacks", From: "internal/authclaims.IsWorker, internal/authclaims.Lacks",
		Do: func(in Args) Answer {
			lacks := ""
			if err := authclaims.Lacks(in.claims(0)); err != nil {
				lacks = err.Error()
			}
			return ok(authclaims.IsWorker(in.claims(0)), lacks)
		},
	},
	{
		Name: "token.stream", In: "claims", Out: "", From: "internal/authclaims.RefusedOnStream",
		Do: func(in Args) Answer { return accepted(authclaims.RefusedOnStream(in.claims(0))) },
	},
	{
		Name: "token.grant", In: "claims commands...", Out: "has wildcard explicit allowed may_create", From: "internal/authclaims.HasGrant, internal/authclaims.Grant and the methods of commandgrant.Grant",
		Do: func(in Args) Answer {
			c := in.claims(0)
			return ok(append([]any{authclaims.HasGrant(c)}, rights(authclaims.Grant(c), in.commands(1))...)...)
		},
	},
	{
		Name: "token.binding", In: "claims now", Out: "scope", From: "internal/authclaims.ResolveBindingScope; the code of a refusal is its reason",
		Do: bindingScope,
	},
	{
		Name: "grant.of", In: "event_types commands...", Out: "wildcard explicit allowed may_create", From: "internal/commandgrant.FromEventTypes, internal/commandgrant.Unrestricted",
		Do: func(in Args) Answer { return ok(rights(in.grant(0), in.commands(1))...) },
	},
	{
		Name: "grant.for_claim", In: "event_types requested...", Out: "commands allowed_all filtered", From: "internal/commandgrant.Grant.ForClaim, Grant.AllowsAll, Grant.Filter",
		Do: func(in Args) Answer {
			grant, requested := in.grant(0), in.commands(1)
			commands := grant.ForClaim(requested)
			return ok(encoded(commands), grant.AllowsAll(commands), encoded(grant.Filter(requested)))
		},
	},
	{
		Name: "grant.reserved", In: "command", Out: "reserved", From: "internal/commandgrant.IsReserved",
		Do: func(in Args) Answer { return ok(commandgrant.IsReserved(in.command(0))) },
	},
}

// rights say what a grant allows of some commands, one truth value for each.
func rights(grant commandgrant.Grant, commands []domain.Command) []any {
	allowed, created := make([]bool, len(commands)), make([]bool, len(commands))
	for i, command := range commands {
		allowed[i], created[i] = grant.Allows(command), grant.MayCreate(command)
	}
	return []any{grant.Wildcard(), encoded(grant.Explicit()), encoded(allowed), encoded(created)}
}

func bindingScope(in Args) Answer {
	scope, err := authclaims.ResolveBindingScope(in.claims(0), in.Time(1))
	var denied *authclaims.BindingDenied
	if errors.As(err, &denied) {
		return Answer{Refusal: &Refusal{Code: denied.Reason, Message: err.Error()}}
	}
	if err != nil {
		return refused(err)
	}
	return ok(encoded(scope))
}

func staticToken(in Args) Answer {
	validator, err := static.NewValidatorFromJSON(json.RawMessage(in.Bytes(0)))
	if err != nil {
		return refused(err)
	}
	c, err := validator.Validate(in.Text(1))
	if err != nil {
		return refused(err)
	}
	return ok(encoded(read{Subject: c.Subject, Email: c.Email, Scopes: c.Scopes, EventTypes: c.EventTypes}), encoded(c.Raw))
}

func keysOfDocument(in Args) Answer {
	keys, outcome := parseKeySet(in.Bytes(0))
	out := append(make([]any, 0, 1+4*len(keys)), outcome)
	for _, kid := range sortedKeys(keys) {
		key := keys[kid]
		out = append(out, kid, key.alg, key.key.N.Bytes(), key.key.E)
	}
	return ok(out...)
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
