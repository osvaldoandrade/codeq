package producer

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// bindingDenials reads how many binding-scoped tokens this stream refused.
func bindingDenials(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "codeq_binding_scope_denied_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "route" && label.GetValue() == streamRoute {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// TestTokensWithAContractOfTheirOwnOpenNoStream: the topic controller works on
// topics and a binding-scoped token over HTTP. Neither opens the producer
// stream, as neither opens the worker stream, and neither creates a task on it.
func TestTokensWithAContractOfTheirOwnOpenNoStream(t *testing.T) {
	const controllerRefusal, bindingRefusal = "a topic-controller token opens no stream", "route_not_allowed"
	token := func(scopes, eventTypes []string) *auth.Claims {
		return &auth.Claims{Subject: "api-key-1", Scopes: scopes, EventTypes: eventTypes, Raw: map[string]any{"tid": "acme"}}
	}
	binding := token([]string{authclaims.PublishScope}, []string{"render"})
	binding.Raw[authclaims.BindingClaim] = map[string]any{}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		// refusal is what the stream ends with, "" for a stream that opens.
		refusal string
		// denials are the refusals counted as a binding's.
		denials float64
	}{
		"a producer":                            {claims: token(nil, nil)},
		"an administrator":                      {claims: token([]string{auth.ScopeAdmin}, nil)},
		"a producer that works too":             {claims: token([]string{auth.ScopeClaim}, []string{"render"})},
		"a topic controller":                    {claims: token([]string{auth.ScopeTopicsManage}, nil), refusal: controllerRefusal},
		"a topic controller with other scopes":  {claims: token([]string{auth.ScopeAdmin, auth.ScopeTopicsManage}, []string{"*"}), refusal: controllerRefusal},
		"a binding":                             {claims: binding, refusal: bindingRefusal, denials: 1},
		"a publish scope that is not a binding": {claims: token([]string{authclaims.PublishScope}, nil), refusal: bindingRefusal, denials: 1},
	} {
		t.Run(name, func(t *testing.T) {
			created := &recordingCreator{}
			stream := &fakeStream{ctx: context.Background(), events: []*producerv1.ProducerEvent{
				{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "tok"}}},
				{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Seq: 1, Command: "render", Payload: []byte(`1`)}}},
			}}
			before := bindingDenials(t)
			err := New(oneByOne{created}, tokenValidator{"tok": tc.claims}, nil).Stream(stream)
			if got := bindingDenials(t) - before; got != tc.denials {
				t.Errorf("%v refusals counted as a binding's, want %v", got, tc.denials)
			}
			if tc.refusal == "" {
				if err != nil || len(created.created()) != 1 {
					t.Fatalf("the stream ended with %v after %q, want one task", err, created.created())
				}
				return
			}
			if status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != tc.refusal {
				t.Errorf("the stream ended with %v, want %s: %s", err, codes.PermissionDenied, tc.refusal)
			}
			if len(created.created()) != 0 || len(stream.sent) != 0 {
				t.Errorf("a refused session created %q and got %v", created.created(), stream.sent)
			}
		})
	}
}
