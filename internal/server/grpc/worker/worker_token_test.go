package worker

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

const tokenOfTest = "tok"

func producerClaims(scopes, eventTypes []string) *auth.Claims {
	return &auth.Claims{Subject: "api-key-1", Scopes: scopes, EventTypes: eventTypes, Raw: map[string]any{"tid": "acme"}}
}

// TestASessionActsForAWorkerWithAName: Hello names the worker, or the subject
// of the token does. A session with neither does not open.
func TestASessionActsForAWorkerWithAName(t *testing.T) {
	const command = "render"
	hello := func(srv *Server, workerID string) (string, error) {
		stream := &eventStream{ctx: context.Background(), events: []*workerpb.WorkerEvent{
			{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: tokenOfTest, WorkerId: workerID}}},
		}}
		if err := srv.Stream(stream); err != nil || len(stream.sent) != 1 {
			return "", err
		}
		return stream.sent[0].GetHelloAck().GetWorkerId(), nil
	}
	for _, tc := range []struct{ subject, workerID, want string }{
		{subject: "api-key-1", workerID: "", want: "api-key-1"},
		{subject: "api-key-1", workerID: " machine-7 ", want: "machine-7"},
		{subject: "", workerID: "machine-7", want: "machine-7"},
		{subject: "", workerID: ""},
		{subject: "", workerID: "  "},
		{subject: " ", workerID: "\t"},
	} {
		claims := producerClaims([]string{auth.ScopeClaim}, []string{command})
		claims.Subject = tc.subject
		producer := producerClaims(nil, nil)
		producer.Subject = tc.subject
		for name, srv := range map[string]*Server{
			"the worker validator accepts it": {Validator: mapValidator{tokenOfTest: claims}},
			"allowProducerAsWorker":           {Validator: mapValidator{}, ProducerValidator: mapValidator{tokenOfTest: producer}, AllowProducerAsWorker: true},
		} {
			got, err := hello(srv, tc.workerID)
			wantStatus := codes.OK
			if tc.want == "" {
				wantStatus = codes.Unauthenticated
			}
			if got != tc.want || status.Code(err) != wantStatus {
				t.Errorf("%s, subject %q and worker_id %q: the session is of %q (%v), want %q and %s", name, tc.subject, tc.workerID, got, err, tc.want, wantStatus)
			}
		}
	}
}
