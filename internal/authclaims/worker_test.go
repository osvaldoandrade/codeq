package authclaims

import (
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

const (
	testRender   = "render"
	testReserved = "cf-logs"
)

// producerToken is what the producer validator returned for a token with
// scopes and event types.
func producerToken(scopes, eventTypes []string) *auth.Claims {
	return &auth.Claims{
		Subject: "api-key-1", Email: "key@example.com", Issuer: "https://issuer.example.com",
		Audience: []string{BindingProducerAudience}, Scopes: scopes, EventTypes: eventTypes,
		Raw: map[string]any{claimTID: "acme"},
	}
}

func TestIsWorker(t *testing.T) {
	t.Parallel()
	all := []string{"codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result"}
	binding := producerToken([]string{auth.ScopeClaim}, []string{testRender})
	binding.Raw[BindingClaim] = map[string]any{}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		want   bool
	}{
		"worker scopes and a grant":                       {producerToken([]string{auth.ScopeClaim, auth.ScopeResult}, []string{testRender}), true},
		"one worker scope among others, and the wildcard": {producerToken([]string{auth.ScopeAdmin, auth.ScopeNack}, []string{"*"}), true},
		"a grant that names a reserved command":           {producerToken([]string{auth.ScopeClaim}, []string{testReserved}), true},

		"no scope and no grant":         {producerToken(nil, nil), false},
		"worker scopes without a grant": {producerToken(all, nil), false},
		"a grant of blank entries":      {producerToken(all, []string{"", " "}), false},
		"an administrator with a grant": {producerToken([]string{auth.ScopeAdmin}, []string{"*"}), false},
		// Its event types let it create the command, not claim it.
		"a producer of a reserved command": {producerToken(nil, []string{testReserved}), false},
		"scopes that only look alike":      {producerToken([]string{"codeq:claims", "claim", "codeq:"}, []string{"*"}), false},
		// It opened the worker subscriptions, which v0.9.0 has removed.
		"a scope that opens nothing any more": {producerToken([]string{"codeq:subscribe"}, []string{testRender}), false},

		"a topic controller":                  {producerToken([]string{auth.ScopeTopicsManage}, nil), false},
		"a topic controller that is a worker": {producerToken(append(slices.Clone(all), auth.ScopeTopicsManage), []string{"*"}), false},
		"a binding":                           {binding, false},
		"a publish scope without a binding":   {producerToken(append(slices.Clone(all), PublishScope), []string{"*"}), false},
		"no claims":                           {nil, false},
	} {
		if got := IsWorker(tc.claims); got != tc.want {
			t.Errorf("%s: a worker %v, want %v", name, got, tc.want)
		}
	}
	for _, scope := range all {
		if !IsWorker(producerToken([]string{scope}, []string{testRender})) {
			t.Errorf("%s and a grant make no worker", scope)
		}
	}
}
