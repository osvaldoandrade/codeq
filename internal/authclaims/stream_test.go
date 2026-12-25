package authclaims

import (
	"errors"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// TestRefusedOnStream: the two tokens with a contract of their own open no
// stream, whatever else they carry. Every other token is judged by what the
// stream asks for.
func TestRefusedOnStream(t *testing.T) {
	t.Parallel()
	binding := producerToken([]string{auth.ScopeClaim}, []string{testRender})
	binding.Raw[BindingClaim] = map[string]any{}
	boundController := producerToken([]string{auth.ScopeTopicsManage}, nil)
	boundController.Raw[BindingClaim] = map[string]any{}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		want   error
	}{
		"a producer":                                {claims: producerToken(nil, nil)},
		"a worker":                                  {claims: producerToken([]string{auth.ScopeClaim}, []string{testRender})},
		"an administrator":                          {claims: producerToken([]string{auth.ScopeAdmin}, nil)},
		"no claims":                                 {},
		"a binding":                                 {binding, ErrStreamNotAllowed},
		"a publish scope without a binding":         {producerToken([]string{PublishScope}, nil), ErrStreamNotAllowed},
		"a topic controller":                        {producerToken([]string{auth.ScopeTopicsManage}, nil), ErrTopicControllerNotAllowed},
		"a topic controller with worker scopes":     {producerToken([]string{auth.ScopeClaim, auth.ScopeTopicsManage}, []string{"*"}), ErrTopicControllerNotAllowed},
		"a topic controller that administers":       {producerToken([]string{auth.ScopeAdmin, auth.ScopeTopicsManage}, nil), ErrTopicControllerNotAllowed},
		"a binding with the controller's scope":     {boundController, ErrStreamNotAllowed},
		"a scope that only looks like a controller": {claims: producerToken([]string{"codeq:topics", "topics:manage"}, nil)},
	} {
		if got := RefusedOnStream(tc.claims); !errors.Is(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
