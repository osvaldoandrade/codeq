package authclaims

import (
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

func TestWhoAdministersItsTenant(t *testing.T) {
	t.Parallel()
	role := func(v any) *auth.Claims { return &auth.Claims{Raw: map[string]any{"role": v}} }
	for name, tc := range map[string]struct {
		claims *auth.Claims
		role   string
		want   bool
	}{
		"no claims":              {nil, "", false},
		"no role and no scope":   {&auth.Claims{}, "", false},
		"the scope":              {&auth.Claims{Scopes: []string{auth.ScopeClaim, auth.ScopeAdmin}}, "", true},
		"another scope":          {&auth.Claims{Scopes: []string{auth.ScopeOperator}}, "", false},
		"the role":               {role("ADMIN"), "ADMIN", true},
		"the role, spelled else": {role(" admin "), "ADMIN", true},
		"another role":           {role("user"), "USER", false},
		"a role that is no text": {role([]any{"ADMIN"}), "", false},
	} {
		if got := Role(tc.claims); got != tc.role {
			t.Errorf("%s: the role is %q, want %q", name, got, tc.role)
		}
		if got := IsAdmin(tc.claims); got != tc.want {
			t.Errorf("%s: an administrator is %t, want %t", name, got, tc.want)
		}
	}
}
