package authclaims

import (
	"errors"
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	testRender   = "render"
	testReserved = "cf-logs"
)

// allWorkerScopes are the five scopes of a worker.
var allWorkerScopes = []string{"codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result"}

// producerToken is what the producer validator returned for a token with
// scopes and event types. nil event types are a token without the claim.
func producerToken(scopes, eventTypes []string) *auth.Claims {
	return &auth.Claims{
		Subject: "api-key-1", Email: "key@example.com", Issuer: "https://issuer.example.com",
		Audience: []string{BindingProducerAudience}, Scopes: scopes, EventTypes: eventTypes,
		Raw: map[string]any{claimTID: "acme"},
	}
}

// bindingToken is a token with the claim of a binding, which holds it to the
// contract of a binding whatever else it carries.
func bindingToken(scopes, eventTypes []string) *auth.Claims {
	claims := producerToken(scopes, eventTypes)
	claims.Raw[BindingClaim] = map[string]any{}
	return claims
}

func TestIsWorker(t *testing.T) {
	t.Parallel()
	all := allWorkerScopes
	for name, tc := range map[string]struct {
		claims *auth.Claims
		want   bool
	}{
		"worker scopes and a grant":                       {producerToken([]string{auth.ScopeClaim, auth.ScopeResult}, []string{testRender}), true},
		"one worker scope among others, and the wildcard": {producerToken([]string{auth.ScopeAdmin, auth.ScopeNack}, []string{"*"}), true},
		"a grant that names a reserved command":           {producerToken([]string{auth.ScopeClaim}, []string{testReserved}), true},
		// The scopes decide for a token without the claim eventTypes.
		"worker scopes and no event types":                {producerToken(all, nil), true},
		"one worker scope among others, no event types":   {producerToken([]string{auth.ScopeSchedulesManage, auth.ScopeHeartbeat}, nil), true},
		"an administrator with a worker scope, no events": {producerToken([]string{auth.ScopeAdmin, auth.ScopeClaim}, nil), true},

		"no scope and no event types": {producerToken(nil, nil), false},
		// A claim that names nothing restricts the token to nothing.
		"worker scopes and an empty list":   {producerToken(all, []string{}), false},
		"worker scopes and blank entries":   {producerToken(all, []string{"", " "}), false},
		"no scope and an empty list":        {producerToken(nil, []string{}), false},
		"an administrator with a grant":     {producerToken([]string{auth.ScopeAdmin}, []string{"*"}), false},
		"an administrator, no event types":  {producerToken([]string{auth.ScopeAdmin}, nil), false},
		"an administrator by its role":      {withRole(producerToken(nil, nil), AdminRole), false},
		"an operator, no event types":       {producerToken([]string{auth.ScopeOperator}, nil), false},
		"a schedule manager, no events":     {producerToken([]string{auth.ScopeSchedulesManage}, nil), false},
		"scopes that only look alike":       {producerToken([]string{"codeq:claims", "claim", "codeq:"}, []string{"*"}), false},
		"look-alike scopes, no event types": {producerToken([]string{"codeq:claims", "claim", "codeq:", " codeq:claim", "CODEQ:CLAIM"}, nil), false},
		// Its event types let it create the command, not claim it.
		"a producer of a reserved command": {producerToken(nil, []string{testReserved}), false},

		"a topic controller":                        {producerToken([]string{auth.ScopeTopicsManage}, nil), false},
		"a topic controller that is a worker":       {producerToken(append(slices.Clone(all), auth.ScopeTopicsManage), []string{"*"}), false},
		"a topic controller with worker scopes":     {producerToken(append(slices.Clone(all), auth.ScopeTopicsManage), nil), false},
		"a binding":                                 {bindingToken([]string{auth.ScopeClaim}, []string{testRender}), false},
		"a binding without event types":             {bindingToken(all, nil), false},
		"a publish scope without a binding":         {producerToken(append(slices.Clone(all), PublishScope), []string{"*"}), false},
		"a publish scope, worker scopes, no events": {producerToken(append(slices.Clone(all), PublishScope), nil), false},
		"no claims": {nil, false},
	} {
		if got := IsWorker(tc.claims); got != tc.want {
			t.Errorf("%s: a worker %v, want %v", name, got, tc.want)
		}
	}
	for _, scope := range all {
		if !IsWorker(producerToken([]string{scope}, []string{testRender})) {
			t.Errorf("%s and a grant make no worker", scope)
		}
		if !IsWorker(producerToken([]string{scope}, nil)) {
			t.Errorf("%s and no event types make no worker", scope)
		}
		if IsWorker(producerToken([]string{scope}, []string{})) {
			t.Errorf("%s and an empty list of event types make a worker", scope)
		}
	}
}

func withRole(claims *auth.Claims, role string) *auth.Claims {
	claims.Raw["role"] = role
	return claims
}

// TestTheGrantOfAToken is the table of ADR 0030, row by row: whether a token
// has a grant, what the grant covers, and what the token lacks when it has
// none.
func TestTheGrantOfAToken(t *testing.T) {
	t.Parallel()
	const other = "export"
	claim := []string{auth.ScopeClaim}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		// wildcard and names describe the grant; a grant with neither is none.
		wildcard bool
		names    []domain.Command
		// lacks is what Lacks answers, "" for a token that works.
		lacks NotAWorker
	}{
		// Row 1: the list decides what the token claims, as it always did.
		"a command":                    {claims: producerToken(claim, []string{testRender}), names: []domain.Command{testRender}},
		"the wildcard":                 {claims: producerToken(claim, []string{"*"}), wildcard: true},
		"the wildcard and a reserved":  {claims: producerToken(claim, []string{"*", testReserved}), wildcard: true, names: []domain.Command{testReserved}},
		"a command next to blanks":     {claims: producerToken(claim, []string{" ", testRender, ""}), names: []domain.Command{testRender}},
		"a command and another scope":  {claims: producerToken([]string{auth.ScopeAdmin}, []string{testRender}), names: []domain.Command{testRender}},
		"a command and no scope":       {claims: producerToken(nil, []string{testRender}), names: []domain.Command{testRender}, lacks: NoScope},
		"a command and an empty scope": {claims: producerToken([]string{}, []string{testRender}), names: []domain.Command{testRender}, lacks: NoScope},

		// Row 2: a claim that names nothing grants nothing, whatever the scopes.
		"an empty list":                   {claims: producerToken(allWorkerScopes, []string{}), lacks: NoCommands},
		"blank entries":                   {claims: producerToken(allWorkerScopes, []string{"", " ", "\t"}), lacks: NoCommands},
		"an empty list and no scope":      {claims: producerToken(nil, []string{}), lacks: NoCommands},
		"an empty list, an admin":         {claims: producerToken([]string{auth.ScopeAdmin, auth.ScopeClaim}, []string{}), lacks: NoCommands},
		"an empty list in a binding":      {claims: bindingToken(allWorkerScopes, []string{}), lacks: NoCommands},
		"an empty list, topic controller": {claims: producerToken([]string{auth.ScopeTopicsManage}, []string{}), lacks: NoCommands},

		// Row 3: no claim, and a worker scope that the token names.
		"no event types, every worker scope": {claims: producerToken(allWorkerScopes, nil), wildcard: true},
		"no event types, one worker scope":   {claims: producerToken([]string{auth.ScopeResult}, nil), wildcard: true},
		"no event types, admin and a worker": {claims: producerToken([]string{auth.ScopeAdmin, auth.ScopeNack}, nil), wildcard: true},

		// Row 4: no claim and no worker scope that the token names.
		"no event types, no scope":            {claims: producerToken(nil, nil), lacks: NoWorkerScope},
		"no event types, an empty scope list": {claims: producerToken([]string{}, nil), lacks: NoWorkerScope},
		"no event types, an administrator":    {claims: producerToken([]string{auth.ScopeAdmin}, nil), lacks: NoWorkerScope},
		"no event types, the role ADMIN":      {claims: withRole(producerToken(nil, nil), AdminRole), lacks: NoWorkerScope},
		"no event types, an operator":         {claims: producerToken([]string{auth.ScopeOperator}, nil), lacks: NoWorkerScope},
		"no event types, look-alike scopes":   {claims: producerToken([]string{"codeq:claims", "codeq:*", "*"}, nil), lacks: NoWorkerScope},
		"no claims at all":                    {claims: nil, lacks: NoWorkerScope},

		// Tokens with a contract of their own are never unrestricted.
		"a binding without event types":          {claims: bindingToken(allWorkerScopes, nil), lacks: NoWorkerScope},
		"a publish scope, no event types":        {claims: producerToken(append(slices.Clone(allWorkerScopes), PublishScope), nil), lacks: NoWorkerScope},
		"a topic controller with worker scopes":  {claims: producerToken(append(slices.Clone(allWorkerScopes), auth.ScopeTopicsManage), nil), lacks: NoWorkerScope},
		"a topic controller, nothing else":       {claims: producerToken([]string{auth.ScopeTopicsManage}, nil), lacks: NoWorkerScope},
		"a binding with its one event type":      {claims: bindingToken(allWorkerScopes, []string{testRender}), names: []domain.Command{testRender}},
		"a topic controller with the wildcard":   {claims: producerToken([]string{auth.ScopeTopicsManage}, []string{"*"}), wildcard: true},
		"a publish scope with worker and a list": {claims: producerToken(append(slices.Clone(allWorkerScopes), PublishScope), []string{testRender}), names: []domain.Command{testRender}},
	} {
		grant := Grant(tc.claims)
		if grant.Wildcard() != tc.wildcard || !slices.Equal(grant.Explicit(), tc.names) {
			t.Errorf("%s: the wildcard %v and the names %q, want %v and %q", name, grant.Wildcard(), grant.Explicit(), tc.wildcard, tc.names)
		}
		has := tc.wildcard || len(tc.names) > 0
		if HasGrant(tc.claims) != has {
			t.Errorf("%s: HasGrant is %v, and Grant says %v", name, HasGrant(tc.claims), has)
		}
		if got := lacks(tc.claims); got != tc.lacks {
			t.Errorf("%s: lacks %q, want %q", name, got, tc.lacks)
		}
		// What the grant covers follows from the two: an ordinary command by
		// its name or by the wildcard, a reserved one by its name alone.
		for _, cmd := range []domain.Command{testRender, other, testReserved, "cf-communications", "CF-LOGS"} {
			want := slices.Contains(tc.names, cmd) || (tc.wildcard && !commandgrant.IsReserved(cmd))
			if grant.Allows(cmd) != want {
				t.Errorf("%s: allows %q is %v, want %v", name, cmd, grant.Allows(cmd), want)
			}
		}
	}
}

// lacks is what Lacks answers about a token, and "" when it answers nil.
func lacks(claims *auth.Claims) NotAWorker {
	var what NotAWorker
	errors.As(Lacks(claims), &what)
	return what
}

// TestNoEventTypesAndAnEmptyListAreDifferentTokens: the same scopes, and the
// only difference is whether the list is nil. One token works on every command
// that is not reserved, the other on none.
func TestNoEventTypesAndAnEmptyListAreDifferentTokens(t *testing.T) {
	t.Parallel()
	without, empty := producerToken(allWorkerScopes, nil), producerToken(allWorkerScopes, []string{})
	if len(without.EventTypes) != len(empty.EventTypes) {
		t.Fatal("the two lists differ in length, and should differ only in being nil")
	}
	if !HasGrant(without) || !IsWorker(without) || Lacks(without) != nil {
		t.Errorf("a token without eventTypes: grant %v, worker %v, lacks %v; want a worker", HasGrant(without), IsWorker(without), Lacks(without))
	}
	if HasGrant(empty) || IsWorker(empty) || lacks(empty) != NoCommands {
		t.Errorf("a token with an empty eventTypes: grant %v, worker %v, lacks %q; want no worker for %q", HasGrant(empty), IsWorker(empty), lacks(empty), NoCommands)
	}
	if grant := Grant(without); !grant.Allows(testRender) || grant.Allows(testReserved) || grant.Explicit() != nil {
		t.Errorf("a token without eventTypes: %+v, want every command that is not reserved and no name", grant)
	}
	if grant := Grant(empty); grant.Wildcard() || grant.Allows(testRender) || grant.Allows(testReserved) {
		t.Errorf("a token with an empty eventTypes: %+v, want nothing", grant)
	}
	// A claim under the grant without a list names its commands, as one under
	// the wildcard does.
	if got := Grant(without).ForClaim(nil); got != nil {
		t.Errorf("a claim without commands is for %q, want nothing", got)
	}
	// Nothing that a token may create follows from its scopes.
	if Grant(without).MayCreate(testReserved) {
		t.Error("a token without eventTypes may create a reserved command")
	}
}
