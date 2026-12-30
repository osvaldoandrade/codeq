package worker

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Platform ADR-0032 §4.8: a wildcard ("*") worker session never claims a
// command beginning with "cf-"; a session whose grant names one keeps it.

func sessionFor(eventTypes ...string) *streamSession {
	return &streamSession{grant: commandgrant.FromEventTypes(eventTypes)}
}

func TestResolveCommands_WildcardFiltersReservedCommands(t *testing.T) {
	s := &Server{}
	got, ok := s.resolveCommands(sessionFor("*"), []string{"GENERATE_MASTER", "cf-logs", " ", "topic-a", "cf-communications"})
	if !ok || !reflect.DeepEqual(got, []domain.Command{"GENERATE_MASTER", "topic-a"}) {
		t.Fatalf("got %v ok=%v, want the ordinary commands only", got, ok)
	}

	// Only reserved commands requested: nothing remains, so the Ready is refused.
	got, ok = s.resolveCommands(sessionFor("*"), []string{"cf-logs", "cf-communications"})
	if ok || len(got) != 0 {
		t.Fatalf("got %v ok=%v, want refusal", got, ok)
	}
}

func TestResolveCommands_WildcardStillClaimsOrdinaryCommands(t *testing.T) {
	s := &Server{}
	got, ok := s.resolveCommands(sessionFor("*"), []string{"GENERATE_MASTER"})
	if !ok || !reflect.DeepEqual(got, []domain.Command{"GENERATE_MASTER"}) {
		t.Fatalf("got %v ok=%v", got, ok)
	}
	// Neither an empty request nor the wildcard names a command, so none
	// reaches the scheduler, which refuses the claim.
	got, ok = s.resolveCommands(sessionFor("*"), nil)
	if !ok || got != nil {
		t.Fatalf("empty request: got %v ok=%v, want nil, true", got, ok)
	}
}

func TestResolveCommands_ExplicitReservedGrantUnchanged(t *testing.T) {
	s := &Server{}
	got, ok := s.resolveCommands(sessionFor("cf-logs"), []string{"cf-logs"})
	if !ok || !reflect.DeepEqual(got, []domain.Command{"cf-logs"}) {
		t.Fatalf("got %v ok=%v, want cf-logs", got, ok)
	}
	got, ok = s.resolveCommands(sessionFor("cf-logs"), nil)
	if !ok || !reflect.DeepEqual(got, []domain.Command{"cf-logs"}) {
		t.Fatalf("empty request: got %v ok=%v, want cf-logs", got, ok)
	}
	if _, ok := s.resolveCommands(sessionFor("cf-logs"), []string{"cf-communications"}); ok {
		t.Fatal("explicit cf-logs grant resolved an unnamed command")
	}
}

// The rule holds for a worker whose token the producer validator accepted.
func TestAWorkerWithAProducersAudienceCannotResolveReservedCommands(t *testing.T) {
	key := &auth.Claims{
		Subject: "api-key", Scopes: []string{auth.ScopeClaim}, EventTypes: []string{commandgrant.Wildcard},
		Raw: map[string]any{"tenantId": "local-tenant"},
	}
	s := &Server{Validator: mapValidator{}, ProducerValidator: mapValidator{"key": key}}
	claims, err := s.authenticate(context.Background(), "key")
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	sess := &streamSession{grant: authclaims.Grant(claims)}
	if _, ok := s.resolveCommands(sess, []string{"cf-logs"}); ok {
		t.Fatal("the wildcard of a token with a producer's audience resolved cf-logs")
	}
}

// TestASessionWithoutEventTypesResolvesWhatIsNotReserved: the scopes of a token
// without the claim eventTypes decide, and its session resolves what one with the
// wildcard resolves. A reserved command takes a token whose eventTypes name it, and an
// empty list is a session that resolves nothing.
func TestASessionWithoutEventTypesResolvesWhatIsNotReserved(t *testing.T) {
	tenant := map[string]any{"tenantId": "local-tenant"}
	scoped := &auth.Claims{Subject: "api-key", Scopes: []string{auth.ScopeClaim}, Raw: tenant}
	for name, s := range map[string]*Server{
		"the worker validator":   {Validator: mapValidator{"key": scoped}},
		"the producer validator": {Validator: mapValidator{}, ProducerValidator: mapValidator{"key": scoped}},
	} {
		claims, err := s.authenticate(context.Background(), "key")
		if err != nil {
			t.Fatalf("%s: authenticate: %v", name, err)
		}
		sess := &streamSession{grant: authclaims.Grant(claims)}
		got, ok := s.resolveCommands(sess, []string{"GENERATE_MASTER", "cf-logs", " ", "topic-a", "cf-communications"})
		if !ok || !reflect.DeepEqual(got, []domain.Command{"GENERATE_MASTER", "topic-a"}) {
			t.Errorf("%s: got %v ok=%v, want the ordinary commands only", name, got, ok)
		}
		if got, ok := s.resolveCommands(sess, []string{"cf-logs", "CF-Communications"}); ok || len(got) != 0 {
			t.Errorf("%s: reserved commands: got %v ok=%v, want a refusal", name, got, ok)
		}
		// The grant names no command, so a Ready without any is for none, and the
		// scheduler refuses it.
		if got, ok := s.resolveCommands(sess, nil); !ok || got != nil {
			t.Errorf("%s: an empty request: got %v ok=%v, want nil, true", name, got, ok)
		}
	}

	// The same token with an empty list opens no session, and its grant resolves nothing.
	empty := &auth.Claims{Subject: "api-key", Scopes: []string{auth.ScopeClaim}, EventTypes: []string{}, Raw: tenant}
	for name, s := range map[string]*Server{
		"the worker validator":   {Validator: mapValidator{"key": empty}},
		"the producer validator": {Validator: mapValidator{}, ProducerValidator: mapValidator{"key": empty}},
	} {
		if _, err := s.authenticate(context.Background(), "key"); !errors.Is(err, authclaims.NoCommands) {
			t.Errorf("%s: an empty list: %v, want %q", name, err, authclaims.NoCommands)
		}
		if got, ok := s.resolveCommands(&streamSession{grant: authclaims.Grant(empty)}, []string{"GENERATE_MASTER"}); ok {
			t.Errorf("%s: an empty list resolved %v", name, got)
		}
	}
}
