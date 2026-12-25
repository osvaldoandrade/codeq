package worker

import (
	"context"
	"reflect"
	"testing"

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
	sess := &streamSession{grant: commandgrant.FromEventTypes(claims.EventTypes)}
	if _, ok := s.resolveCommands(sess, []string{"cf-logs"}); ok {
		t.Fatal("the wildcard of a token with a producer's audience resolved cf-logs")
	}
}
