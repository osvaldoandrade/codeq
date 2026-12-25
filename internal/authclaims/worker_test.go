package authclaims

import (
	"reflect"
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

const (
	testRender         = "render"
	testReserved       = "cf-logs"
	testWorkerAudience = "codeq-worker-test"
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

func TestWorkerClaims(t *testing.T) {
	t.Parallel()
	all := []string{"codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result", "codeq:subscribe"}
	binding := producerToken([]string{auth.ScopeClaim}, []string{testRender})
	binding.Raw[BindingClaim] = map[string]any{}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		// alone are the scopes and event types the token works with by
		// itself, nil when it is no worker.
		alone [][]string
		// promoted are its event types under allowProducerAsWorker, with
		// every worker scope; nil when the setting does not help it either.
		promoted []string
	}{
		"worker scopes and a grant": {
			claims:   producerToken([]string{auth.ScopeClaim, auth.ScopeResult}, []string{testRender}),
			alone:    [][]string{{auth.ScopeClaim, auth.ScopeResult}, {testRender}},
			promoted: []string{"*", testRender},
		},
		"one worker scope among others, and the wildcard": {
			claims:   producerToken([]string{auth.ScopeAdmin, auth.ScopeSubscribe}, []string{"*"}),
			alone:    [][]string{{auth.ScopeAdmin, auth.ScopeSubscribe}, {"*"}},
			promoted: []string{"*", "*"},
		},
		// The wildcard covers no reserved command, so the setting may not
		// replace a grant that names one.
		"a grant that names a reserved command": {
			claims:   producerToken([]string{auth.ScopeClaim}, []string{testReserved}),
			alone:    [][]string{{auth.ScopeClaim}, {testReserved}},
			promoted: []string{"*", testReserved},
		},
		"no scope and no grant":         {claims: producerToken(nil, nil), promoted: []string{"*"}},
		"worker scopes without a grant": {claims: producerToken(all, nil), promoted: []string{"*"}},
		"a grant of blank entries":      {claims: producerToken(all, []string{"", " "}), promoted: []string{"*"}},
		"an administrator with a grant": {claims: producerToken([]string{auth.ScopeAdmin}, []string{"*"}), promoted: []string{"*"}},
		// Its event types let it create the command. Without a worker scope
		// they never let it claim one, whatever the setting.
		"a producer of a reserved command": {claims: producerToken(nil, []string{testReserved}), promoted: []string{"*"}},
		"scopes that only look alike":      {claims: producerToken([]string{"codeq:claims", "claim", "codeq:"}, []string{"*"}), promoted: []string{"*"}},

		"a topic controller":                  {claims: producerToken([]string{auth.ScopeTopicsManage}, nil)},
		"a topic controller that is a worker": {claims: producerToken(append(slices.Clone(all), auth.ScopeTopicsManage), []string{"*"})},
		"a binding":                           {claims: binding},
		"a publish scope without a binding":   {claims: producerToken(append(slices.Clone(all), PublishScope), []string{"*"})},
		"no claims":                           {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var before auth.Claims
			if tc.claims != nil {
				before = *tc.claims
				before.Scopes, before.EventTypes = slices.Clone(tc.claims.Scopes), slices.Clone(tc.claims.EventTypes)
			}

			alone := WorkerClaims(tc.claims, false, testWorkerAudience)
			switch {
			case tc.alone == nil && alone != nil:
				t.Errorf("works by itself with %+v, want no worker", alone)
			case tc.alone != nil && alone != tc.claims:
				t.Errorf("works by itself with %+v, want its own claims", alone)
			case tc.alone != nil && !reflect.DeepEqual([][]string{alone.Scopes, alone.EventTypes}, tc.alone):
				t.Errorf("works by itself with %q for %q, want %q", alone.Scopes, alone.EventTypes, tc.alone)
			}

			promoted := WorkerClaims(tc.claims, true, testWorkerAudience)
			if tc.promoted == nil {
				if promoted != nil {
					t.Errorf("promoted to %+v, want no worker", promoted)
				}
				return
			}
			want := &auth.Claims{
				Subject: "api-key-1", Email: "key@example.com", Issuer: "producer", Audience: []string{testWorkerAudience},
				Scopes: all, EventTypes: tc.promoted, Raw: tc.claims.Raw,
			}
			if !reflect.DeepEqual(promoted, want) {
				t.Fatalf("promoted to %+v, want %+v", promoted, want)
			}
			// A validator may hand out the same claims for every request, so
			// a promotion must leave them, and the next one, alone.
			promoted.Scopes[0], promoted.EventTypes[0] = "changed", "changed"
			if !reflect.DeepEqual(*tc.claims, before) {
				t.Errorf("the token's own claims changed: %+v, were %+v", tc.claims, before)
			}
			if again := WorkerClaims(tc.claims, true, testWorkerAudience); !reflect.DeepEqual(again, want) {
				t.Errorf("the next promotion gives %+v, want %+v", again, want)
			}
		})
	}
}
