package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

type mapValidator map[string]*auth.Claims

func (m mapValidator) Validate(token string) (*auth.Claims, error) {
	if claims, ok := m[token]; ok {
		return claims, nil
	}
	return nil, errors.New("invalid token")
}

func TestAuthenticateRefusesBindingScopedTokens(t *testing.T) {
	binding := &auth.Claims{
		Subject: "codefoundry:workload:a:b:c:d", EventTypes: []string{"topic-a"},
		Scopes: []string{"codeq:claim"}, Raw: map[string]any{authclaims.BindingClaim: map[string]any{}},
	}
	publish := &auth.Claims{Subject: "p", Scopes: []string{authclaims.PublishScope}, Raw: map[string]any{"tid": "conveste"}}
	legacy := &auth.Claims{Subject: "legacy-producer", Raw: map[string]any{"tenantId": "local-tenant"}}
	s := &Server{
		Validator:         mapValidator{"binding": binding},
		ProducerValidator: mapValidator{"publish": publish, "legacy": legacy},
	}
	for _, token := range []string{"binding", "publish"} {
		if _, err := s.authenticate(context.Background(), token); !errors.Is(err, authclaims.ErrStreamNotAllowed) {
			t.Fatalf("%s: err = %v, want ErrStreamNotAllowed", token, err)
		}
	}
	// A producer without a binding is no worker either, for the reason that the
	// worker validator refuses its token.
	if claims, err := s.authenticate(context.Background(), "legacy"); claims != nil || err == nil || errors.Is(err, authclaims.ErrStreamNotAllowed) {
		t.Fatalf("a producer without a binding: %+v, %v", claims, err)
	}
}
