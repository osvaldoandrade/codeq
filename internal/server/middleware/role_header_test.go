package middleware

import (
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// ADR 0018 rule 7: nothing that widens access depends on a default. The
// X-Role request header names the role of a token that carries none only
// when devAllowRoleHeader is set, whatever the environment is called.

const (
	tokPlainProducer = "plain-producer"
	pathAdminQueues  = "/v1/codeq/admin/queues"
)

// roleHeaderRouter is the production route set with a producer token that
// carries no role, the only kind of token the header can speak for.
func roleHeaderRouter(cfg *config.Config) *routerFixture {
	f := newBindingRouter(cfg)
	f.producer[tokPlainProducer] = &auth.Claims{Subject: "plain", Raw: map[string]any{testClaimTenantID: "local-tenant"}}
	return f
}

func TestRoleHeaderIsIgnoredUnlessTheSettingIsOn(t *testing.T) {
	for name, cfg := range map[string]*config.Config{
		"default configuration":       {},
		"env dev":                     {Env: "dev"},
		"env prod":                    {Env: "prod"},
		"env dev, setting stated":     {Env: "dev", DevAllowRoleHeader: false},
		"no configuration (embedded)": nil,
	} {
		f := roleHeaderRouter(cfg)
		for _, header := range []string{"ADMIN", "admin", " Admin "} {
			code, body := f.do(t, http.MethodPost, routeTasks, tokPlainProducer, roleHeader, header)
			if code != http.StatusOK || body[claimRole] != "USER" {
				t.Errorf("%s: X-Role %q gave role %v (status %d), want USER", name, header, body[claimRole], code)
			}
			if code, _ := f.do(t, http.MethodGet, pathAdminQueues, tokPlainProducer, roleHeader, header); code != http.StatusUnauthorized {
				t.Errorf("%s: X-Role %q reached an admin route: status %d, want 401", name, header, code)
			}
			// The route that accepts either token kind resolves the role
			// the same way.
			if code, body := f.do(t, http.MethodGet, pathTask1, tokPlainProducer, roleHeader, header); code != http.StatusOK || body[claimRole] != "USER" {
				t.Errorf("%s: any-auth route gave role %v (status %d), want USER", name, body[claimRole], code)
			}
		}
	}
}

func TestRoleHeaderIsHonoredWithTheSettingWhateverTheEnv(t *testing.T) {
	for _, env := range []string{"dev", "prod", ""} {
		f := roleHeaderRouter(&config.Config{Env: env, DevAllowRoleHeader: true})
		code, body := f.do(t, http.MethodPost, routeTasks, tokPlainProducer, roleHeader, " admin ")
		if code != http.StatusOK || body[claimRole] != roleAdmin {
			t.Errorf("env %q: role %v (status %d), want ADMIN from the header", env, body[claimRole], code)
		}
		if code, _ := f.do(t, http.MethodGet, pathAdminQueues, tokPlainProducer, roleHeader, roleAdmin); code != http.StatusOK {
			t.Errorf("env %q: admin route with the header: status %d, want 200", env, code)
		}
		// Without the header the token has no role to take.
		if code, body := f.do(t, http.MethodPost, routeTasks, tokPlainProducer); code != http.StatusOK || body[claimRole] != "USER" {
			t.Errorf("env %q: role without the header = %v (status %d), want USER", env, body[claimRole], code)
		}
		if code, _ := f.do(t, http.MethodGet, pathAdminQueues, tokPlainProducer); code != http.StatusUnauthorized {
			t.Errorf("env %q: admin route without the header: status %d, want 401", env, code)
		}
	}
}

// TestRoleInTheTokenWinsOverTheHeader: the header never replaces a role the
// token carries, with the setting on or off.
func TestRoleInTheTokenWinsOverTheHeader(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		f := roleHeaderRouter(&config.Config{Env: "dev", DevAllowRoleHeader: allowed})
		code, body := f.do(t, http.MethodPost, routeTasks, tokLegacyProducer, roleHeader, "USER")
		if code != http.StatusOK || body[claimRole] != roleAdmin {
			t.Errorf("setting %v: role %v (status %d), want the token's ADMIN", allowed, body[claimRole], code)
		}
		if code, _ := f.do(t, http.MethodGet, pathAdminQueues, tokLegacyProducer, roleHeader, "USER"); code != http.StatusOK {
			t.Errorf("setting %v: an administrator token was refused: status %d", allowed, code)
		}
	}
}
